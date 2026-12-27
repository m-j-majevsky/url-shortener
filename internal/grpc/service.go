// Package grpc содержит gRPC-фасад над сервисным слоем: реализацию
// ShortenerServiceServer (сокращение URL, раскрытие, список URL пользователя),
// сборку grpc.Server и перехватчики — gRPC-аналоги HTTP-middleware.
// Бизнес-логика общая с HTTP (internal/service), различия только в
// транспортном слое; эквивалентность транспортов описана в ARCHITECTURE.md.
package grpc

import (
	"context"
	"errors"
	"fmt"
	"time"

	valid "github.com/asaskevich/govalidator/v12"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/m-j-majevsky/url-shortener/api"
	"github.com/m-j-majevsky/url-shortener/internal/audit"
	"github.com/m-j-majevsky/url-shortener/internal/auth"
	"github.com/m-j-majevsky/url-shortener/internal/config"
	enc "github.com/m-j-majevsky/url-shortener/internal/encoding"
	"github.com/m-j-majevsky/url-shortener/internal/model"
	"github.com/m-j-majevsky/url-shortener/internal/service"
)

// procTimeout — таймаут обработки одного запроса к сервисному слою.
// Значение и семантика зеркальны handler.procTimeout: функциональная
// эквивалентность транспортов включает и время жизни контекста запроса.
const procTimeout = 5 * time.Second

// ---------------------------------------------------------------------------
// Интерфейсы сервиса.
// Сигнатуры те же, что у соответствующих интерфейсов internal/handler.
// Подробные комментарии к методам см. в ../service/shortener.go.
// ---------------------------------------------------------------------------

// ShortURLCreator — сокращение одного URL.
type ShortURLCreator interface {
	GenerateAndStore(ctx context.Context, longURL, userID string) (string, error)
}

// ShortURLGetter — обратное преобразование короткого токена в исходный URL.
type ShortURLGetter interface {
	Resolve(ctx context.Context, token string) (string, error)
}

// UserURLsLister — список сокращённых URL пользователя.
type UserURLsLister interface {
	ListUserURLs(ctx context.Context, userID string) (model.UserURLsRes, error)
}

// UserRegistrator — проверка существования и анонимная регистрация пользователя.
type UserRegistrator interface {
	CheckUserExists(ctx context.Context, uid string) (bool, error)
	CreateUser(ctx context.Context) (string, error)
}

// Shortener — составной интерфейс сервисного слоя, используемый gRPC-сервером.
type Shortener interface {
	ShortURLCreator
	ShortURLGetter
	UserURLsLister
	UserRegistrator
}

// ShortenerServerParams — параметры сборки gRPC-сервера; заполняется
// NewShortenerServerParams (зеркально handler.RouterParams/NewRouterParams).
type ShortenerServerParams struct {
	Service Shortener
	// BaseURL — базовый URL сервиса: префикс коротких ссылок в ответах.
	BaseURL string
	// Auditor — рассылка событий аудита; nil (значение по умолчанию)
	// означает, что аудит отключён.
	Auditor audit.Notifier
	// Logger — логгер; если nil — используется no-op.
	Logger *zap.Logger
}

// NewShortenerServerParams формирует ShortenerServerParams из конфигурации,
// сервиса, аудитора и логгера (зеркально handler.NewRouterParams).
func NewShortenerServerParams(cfg config.ApplicationConfig, svc Shortener, auditor audit.Notifier, log *zap.Logger) ShortenerServerParams {
	return ShortenerServerParams{
		Service: svc,
		BaseURL: cfg.TargetBaseURL,
		Auditor: auditor,
		Logger:  log,
	}
}

// ShortenerServer — gRPC-реализация сервиса: три RPC-метода поверх тех же
// операций сервисного слоя, что и HTTP-хендлеры. Конфигурируется через
// ShortenerServerParams.
type ShortenerServer struct {
	api.UnimplementedShortenerServiceServer

	service Shortener
	baseURL string
	auditor audit.Notifier // nil — аудит отключён
	log     *zap.Logger
}

// NewShortenerServer собирает gRPC-сервер хендлеров.
func NewShortenerServer(params ShortenerServerParams) *ShortenerServer {
	log := params.Logger
	if log == nil {
		log = zap.NewNop()
	}
	return &ShortenerServer{
		service: params.Service,
		baseURL: params.BaseURL,
		auditor: params.Auditor,
		log:     log,
	}
}

// ShortenURL обрабатывает RPC ShortenURL: сокращение одной ссылки.
// Зеркально shortenLongURLForJSON: userID из контекста (кладёт interceptor
// аутентификации), валидация URL тем же правилом (model.ShortenReq),
// таймаут procTimeout, короткая ссылка с префиксом baseURL.
//
// Конфликт ErrOriginalURLExists мапится в codes.AlreadyExists с деталями
// URLAlreadyExists: в HTTP тело ответа 409 содержит короткую ссылку уже
// существующей записи, rich error model — способ передать те же данные
// в gRPC-ошибке, не потеряв их (в отличие от вложения в текст статуса).
// Конфликт считается успешной обработкой и для аудита (зеркально HTTP:
// «ссылка зарегистрирована, клиент получил короткий URL»).
func (s *ShortenerServer) ShortenURL(ctx context.Context, req *api.URLShortenRequest) (*api.URLShortenResponse, error) {
	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		s.log.Error("ID пользователя не найден в контексте: interceptor аутентификации не сработал")
		return nil, status.Error(codes.Internal, "internal error")
	}

	// Валидация тем же правилом, что и HTTP: model.ShortenReq — общий
	// контракт валидации транспортных слоёв.
	mReq := model.ShortenReq{URL: req.GetUrl()}
	if isValidReqBody, validatorErr := valid.ValidateStruct(mReq); validatorErr != nil || !isValidReqBody {
		s.log.Debug("ошибка валидации запроса", zap.Error(validatorErr))
		return nil, status.Error(codes.InvalidArgument, "url отсутствует или не является корректным URL")
	}

	rpcCtx, cancel := context.WithTimeout(ctx, procTimeout)
	defer cancel()

	token, err := s.service.GenerateAndStore(rpcCtx, mReq.URL, userID)
	if err != nil {
		var eoue *service.ErrOriginalURLExists
		if !errors.As(err, &eoue) {
			s.log.Debug("ошибка предоставления короткого URL", zap.Error(err))
			return nil, status.Error(codes.Internal, "internal error")
		}

		// Данные для пользователя есть: сервис вернул существующий токен
		// вместе с ошибкой конфликта. Код AlreadyExists + деталь с короткой
		// ссылкой — зеркально HTTP 409 с телом {"result": "baseURL/token"}.
		result := fmt.Sprintf("%s/%s", s.baseURL, token)
		st := status.New(codes.AlreadyExists, "URL уже сокращён ранее")
		if withDetails, derr := st.WithDetails((&api.URLAlreadyExists_builder{ShortUrl: &result}).Build()); derr == nil {
			st = withDetails
		} else {
			// Сбой упаковки деталей — статус остаётся без деталей,
			// потеря данных о ссылке недопустима — дублируем её в тексте.
			s.log.Debug("не удалось упаковать детали ошибки AlreadyExists", zap.Error(derr))
			st = status.New(codes.AlreadyExists, fmt.Sprintf("URL уже сокращён ранее: %s", result))
		}

		// Аудит: зеркально HTTP — конфликт тоже считается успешной обработкой.
		audit.Emit(s.auditor, audit.ActionShorten, userID, mReq.URL)
		return nil, st.Err()
	}

	result := fmt.Sprintf("%s/%s", s.baseURL, token)
	// Аудит: запрос обработан успешно — shorten-событие с оригинальным URL.
	audit.Emit(s.auditor, audit.ActionShorten, userID, mReq.URL)

	return (&api.URLShortenResponse_builder{Result: &result}).Build(), nil
}

// ExpandURL обрабатывает RPC ExpandURL: возвращает исходный URL по токену.
// Зеркально resolveShortURL за вычетом редиректа: в gRPC вместо HTTP 307
// клиент получает исходный URL строкой. Публичный метод: interceptor
// аутентификации на него не действует, userID в контексте может отсутствовать.
func (s *ShortenerServer) ExpandURL(ctx context.Context, req *api.URLExpandRequest) (*api.URLExpandResponse, error) {
	token := req.GetId()
	if err := enc.IsValidBase62(token); err != nil {
		s.log.Debug("ошибка валидации URL-токена", zap.Error(err))
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	rpcCtx, cancel := context.WithTimeout(ctx, procTimeout)
	defer cancel()

	url, err := s.service.Resolve(rpcCtx, token)
	if err == nil {
		// Аудит: пользователь прошёл по короткой ссылке — follow-событие.
		// user_id не заполняется, зеркально HTTP: метод публичен, надёжно
		// определить пользователя нельзя (событие предусматривает пустой ID).
		audit.Emit(s.auditor, audit.ActionFollow, "", url)

		return (&api.URLExpandResponse_builder{Result: &url}).Build(), nil
	}

	var etnf *service.ErrTokenNotFound
	if errors.As(err, &etnf) {
		s.log.Debug(fmt.Sprintf("токен %s не найден", token), zap.Error(etnf))
		return nil, status.Error(codes.NotFound, "URL не зарегистрирован")
	}

	var etid *service.ErrTokenIsDeleted
	if errors.As(err, &etid) {
		s.log.Debug(fmt.Sprintf("токен %s удалён", token), zap.Error(etid))
		// Отдельного gRPC-кода для HTTP 410 Gone нет; используем NotFound.
		return nil, status.Error(codes.NotFound, fmt.Sprintf("Токен %s удален", etid.Token))
	}

	s.log.Debug("ошибка разрешения токена "+token, zap.Error(err))
	return nil, status.Error(codes.Internal, "internal error")
}

// ListUserURLs обрабатывает RPC ListUserURLs: список сокращённых ссылок
// пользователя. Зеркально getUserURLs; пустой список передаётся пустым
// полем url (аналог HTTP 204 No Content без тела).
func (s *ShortenerServer) ListUserURLs(ctx context.Context, _ *emptypb.Empty) (*api.UserURLsResponse, error) {
	userID, ok := auth.UserIDFromContext(ctx)
	if !ok {
		s.log.Error("ID пользователя не найден в контексте: interceptor аутентификации не сработал")
		return nil, status.Error(codes.Internal, "internal error")
	}

	rpcCtx, cancel := context.WithTimeout(ctx, procTimeout)
	defer cancel()

	res, err := s.service.ListUserURLs(rpcCtx, userID)
	if err != nil {
		s.log.Debug("ошибка получения списка URL пользователя "+userID, zap.Error(err))
		return nil, status.Error(codes.Internal, "internal error")
	}

	urls := make([]*api.URLData, 0, len(res))
	for i := range res {
		shortURL := fmt.Sprintf("%s/%s", s.baseURL, res[i].ShortURL)
		originalURL := res[i].OriginalURL
		urls = append(urls, (&api.URLData_builder{ShortUrl: &shortURL, OriginalUrl: &originalURL}).Build())
	}

	return (&api.UserURLsResponse_builder{Url: urls}).Build(), nil
}
