package grpc

import (
	"context"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/m-j-majevsky/url-shortener/api"
	"github.com/m-j-majevsky/url-shortener/internal/auth"
	"github.com/m-j-majevsky/url-shortener/internal/config"
)

// authHeader — ключ metadata с JWT-токеном пользователя; зеркально cookie
// HTTP-транспорта. Клиент передаёт заголовок authorization в запросе,
// сервер выдаёт (или перевыдаёт) токен в заголовках ответа (grpc.SetHeader),
// как HTTP-сервер выдаёт cookie в Set-Cookie.
const authHeader = "authorization"

// protectedMethods — RPC-методы, требующие аутентификации; аналог группы
// защищённых эндпоинтов в handler.NewRouter (CookieMiddleware на группу).
var protectedMethods = map[string]struct{}{
	api.ShortenerService_ShortenURL_FullMethodName:   {},
	api.ShortenerService_ListUserURLs_FullMethodName: {},
}

// AuthParams — параметры перехватчика аутентификации: интерфейс регистрации
// пользователей, ключ подписи JWT и время жизни токена. Зеркально
// handler.UserCookieParams за вычетом имени cookie.
type AuthParams struct {
	Users      UserRegistrator
	SigningKey []byte
	TokenTTL   time.Duration
	// Logger — логгер перехватчика; если nil — используется no-op.
	Logger *zap.Logger
}

// NewAuthParams собирает AuthParams из конфигурации, сервиса и логгера
// (зеркально handler.NewUserCookieParams). TTL берётся тот же, что и у
// cookie.
func NewAuthParams(cfg config.ApplicationConfig, users UserRegistrator, log *zap.Logger) AuthParams {
	return AuthParams{
		Users:      users,
		SigningKey: cfg.SigningKey,
		TokenTTL:   cfg.CookieUserIDTTL,
		Logger:     log,
	}
}

// unaryLoggingInterceptor — логирование входящих RPC; аналог logger.WithLogging
// из HTTP-транспорта с поправкой на структуру gRPC-запроса:
// uri — полный метод вызова (сервис/метод), метод отдельным полем не
// передаётся, статус — численный код grpc/status, размер — размер
// protobuf-сообщения ответа (вместо HTTP-байтов тела). Ошибка ответа
// логируется полем error: для gRPC «статус» и «текст» неразделимы,
// терять причину при неудаче недопустимо.
func unaryLoggingInterceptor(log *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		duration := time.Since(start)

		// status.Code(nil) возвращает codes.OK — ветка без if.
		code := status.Code(err)
		var size int
		if m, ok := resp.(proto.Message); ok {
			size = proto.Size(m)
		}

		log.Info("входящий запрос",
			zap.String("uri", info.FullMethod),
			zap.Duration("duration", duration),
		)
		log.Info("ответ сервера",
			zap.Int("status", int(code)),
			zap.Int("size", size),
		)
		if err != nil {
			log.Info("ответ сервера: ошибка", zap.Error(err))
		}

		return resp, err
	}
}

// unaryAuthInterceptor — аутентификация по metadata; аналог CookieMiddleware.
//
// Алгоритм зеркален HTTP-версии:
//   - заголовок authorization отсутствует или токен невалиден — создаётся
//     новый пользователь через UserRegistrator, новый JWT выдаётся клиенту
//     в заголовке authorization ответа;
//   - токен валиден, но не содержит ID пользователя — codes.Unauthenticated
//     (аналог HTTP 401 при пустой cookie);
//   - токен валиден, пользователя в хранилище нет — codes.Unauthenticated
//     (аналог HTTP 401);
//   - токен валиден, пользователь существует — userID кладётся в контекст
//     (auth.WithUserID) и обработка передаётся дальше.
func unaryAuthInterceptor(p AuthParams) grpc.UnaryServerInterceptor {
	log := p.Logger
	if log == nil {
		log = zap.NewNop()
	}

	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if _, protected := protectedMethods[info.FullMethod]; !protected {
			return handler(ctx, req)
		}

		var token string
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if values := md.Get(authHeader); len(values) > 0 {
				token = values[0]
			}
		}

		if token == "" {
			// Заголовка нет — анонимное подключение: выдаём нового пользователя
			// и токен (аналог отсутствующей cookie в HTTP).
			return issueNewUser(ctx, req, handler, p, log)
		}

		userID, err := auth.ParseUserIDJWT(token, p.SigningKey)
		if err != nil {
			// Невалидный токен зеркально невалидной cookie: ошибки парсинга
			// и подписи трактуются как «требуется новый токен».
			log.Debug("токен не прошёл проверку, выдаётся новый", zap.Error(err))
			return issueNewUser(ctx, req, handler, p, log)
		}
		if userID == "" {
			// Валидный токен без ID пользователя — аналог пустой cookie: 401.
			return nil, status.Error(codes.Unauthenticated, "токен не содержит ID пользователя")
		}

		found, err := p.Users.CheckUserExists(ctx, userID)
		if err != nil {
			log.Error("ошибка проверки пользователя в хранилище", zap.Error(err))
			return nil, status.Error(codes.Internal, "internal error")
		}
		if !found {
			// Валидный токен неизвестного пользователя — 401 зеркально HTTP.
			return nil, status.Error(codes.Unauthenticated, "неизвестный пользователь")
		}

		return handler(auth.WithUserID(ctx, userID), req)
	}
}

// issueNewUser регистрирует анонимного пользователя, подписывает JWT и
// выдаёт токен клиенту в заголовке authorization ответа (grpc.SetHeader),
// затем кладёт userID в контекст и передаёт обработку дальше.
func issueNewUser(ctx context.Context, req any, handler grpc.UnaryHandler, p AuthParams, log *zap.Logger) (any, error) {
	userID, err := p.Users.CreateUser(ctx)
	if err != nil {
		log.Error("ошибка создания пользователя", zap.Error(err))
		return nil, status.Error(codes.Internal, "internal error")
	}

	token, err := auth.GenerateUserIDJWT(userID, p.TokenTTL, p.SigningKey)
	if err != nil {
		log.Error("ошибка подписания JWT", zap.Error(err))
		return nil, status.Error(codes.Internal, "internal error")
	}

	if setErr := grpc.SetHeader(ctx, metadata.Pairs(authHeader, token)); setErr != nil {
		// Заголовки не отправляются в единственном сценарии — при сбое самого
		// RPC-потока; RPC всё равно завершается ошибкой, поэтому потеря
		// выдачи токена не оставляет клиента без аутентификации на «полуработающем»
		// соединении. Только фиксируем факт в логе.
		log.Warn("не удалось отправить заголовок с токеном", zap.Error(setErr))
	}

	return handler(auth.WithUserID(ctx, userID), req)
}
