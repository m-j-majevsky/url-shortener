// package grpc_test — bufconn-тесты gRPC-транспорта url-shortener.
//
// Тесты прогоняют полный стек grpc.Server: цепочку перехватчиков (логирование,
// затем аутентификация — зеркально последовательности logger.WithLogging и
// CookieMiddleware в HTTP-роутере), gRPC-хендлер ShortenerServer и мок
// сервисного слоя (internal/grpc/mocks, композитный Shortener). Транспорт —
// bufconn: слушатель в памяти, без сокетов; при этом проверяется реальный
// wire-формат protobuf и реальная работа metadata.
//
// Покрытие:
//   - паритет кодов ошибок с HTTP: InvalidArgument, AlreadyExists с деталями
//     URLAlreadyExists (rich error model), NotFound (не найден и удалён),
//     Internal;
//   - аутентификация: анонимный клиент получает новый токен в заголовке
//     authorization ответа; невалидный токен перевыпускается; валидный токен
//     неизвестного пользователя и токен без ID — codes.Unauthenticated;
//     ошибки хранилища — codes.Internal; ExpandURL публичен;
//   - аудит: shorten-события (включая конфликт) с userID, follow-событие
//     с пустым userID; Emit синхронен, поэтому события проверяются сразу
//     после возврата RPC;
//   - логирование: две записи Info на вызов и запись об ошибке;
//   - конкурентность: параллельные анонимные вызовы получают разные токены
//     и разные userID (проверка машинерии перехватчиков под нагрузкой).
//
// Управление сервисным слоем — mockery-моки: незапланированный вызов сервиса
// уронит тест, как и в HTTP-тестах handler/router_test.go. Там, где «метод
// не должен вызываться» — значимое утверждение, рядом ставится .Maybe()
// с безобидным возвратом и явная проверка числа вызовов: паника мока в
// gRPC-хендлере (в отличие от net/http) убила бы весь тестовый процесс.
package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	grpcapi "github.com/m-j-majevsky/url-shortener/internal/grpc"
	"github.com/m-j-majevsky/url-shortener/internal/grpc/mocks"

	"github.com/m-j-majevsky/url-shortener/api"
	"github.com/m-j-majevsky/url-shortener/internal/audit"
	"github.com/m-j-majevsky/url-shortener/internal/auth"
	"github.com/m-j-majevsky/url-shortener/internal/config"
	"github.com/m-j-majevsky/url-shortener/internal/model"
	"github.com/m-j-majevsky/url-shortener/internal/service"
)

// Ключ подписи, базовый URL и userID для тестового стека.
const (
	testSigningKey = "test-signing-key"
	testBaseURL    = "http://test.example"
	testUserID     = "user-1"
)

// auditCollector — приёмник аудита в памяти. Notify вызывается Emit'ом
// синхронно из хендлера, поэтому после возврата RPC-вызова все события
// уже в слайсе — никаких гонок и задержек ожидания.
type auditCollector struct {
	mu     sync.Mutex
	events []audit.AuditEvent
}

// Notify реализует audit.Notifier.
func (c *auditCollector) Notify(e audit.AuditEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

// snapshot возвращает копию собранных событий.
func (c *auditCollector) snapshot() []audit.AuditEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]audit.AuditEvent(nil), c.events...)
}

// stack — собранный bufconn-стек: grpc.Server с перехватчиками и хендлером
// над моком сервиса + клиент. Один стек — один тест: моки привязаны к t.
type stack struct {
	svc      *mocks.MockShortener
	auditLog *auditCollector
	client   api.ShortenerServiceClient
	logs     *observer.ObservedLogs // записи перехватчика логирования
}

// startStack собирает bufconn-стек под тест. Сервер и клиент останавливаются
// в Cleanup: сначала клиент, затем сервер (Stop, не GracefulStop — вызовов
// в полёте к этому моменту нет).
func startStack(t *testing.T) *stack {
	t.Helper()

	cfg := config.ApplicationConfig{
		TargetBaseURL:   testBaseURL,
		SigningKey:      []byte(testSigningKey),
		CookieUserIDTTL: time.Hour,
	}

	svc := mocks.NewMockShortener(t)
	collector := &auditCollector{}

	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	handler := grpcapi.NewShortenerServer(grpcapi.NewShortenerServerParams(cfg, svc, collector, logger))
	srv := grpcapi.NewServer(grpcapi.NewServerParams(cfg, handler, svc, logger))

	lis := bufconn.Listen(64 * 1024)
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)

	t.Cleanup(func() {
		conn.Close()
		srv.Stop()
	})

	return &stack{
		svc:      svc,
		auditLog: collector,
		client:   api.NewShortenerServiceClient(conn),
		logs:     logs,
	}
}

// signToken подписывает JWT с userID под ключ тестового стека.
func signToken(t *testing.T, userID string) string {
	t.Helper()
	token, err := auth.GenerateUserIDJWT(userID, time.Hour, []byte(testSigningKey))
	require.NoError(t, err)
	return token
}

// ctxWithToken добавляет в исходящий контекст заголовок authorization
// (то, что в HTTP делает cookie).
func ctxWithToken(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", token)
}

// requireCode проверяет, что err — gRPC-ошибка с кодом want, и возвращает
// статус для дальнейших проверок (детали, текст).
func requireCode(t *testing.T, err error, want codes.Code) *status.Status {
	t.Helper()
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok, "ошибка должна быть gRPC-статусом: %v", err)
	require.Equal(t, want, st.Code())
	return st
}

// callsOf считает вызовы метода по моку — для проверок «не вызывался».
func callsOf(t *testing.T, m *mock.Mock, method string) int {
	t.Helper()
	n := 0
	for _, c := range m.Calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

// ptr возвращает указатель на строку (конструкторы builder-типов Opaque API).
func ptr(s string) *string { return &s }

// urlReq собирает запрос ShortenURL.
func urlReq(t *testing.T, url string) *api.URLShortenRequest {
	t.Helper()
	return (&api.URLShortenRequest_builder{Url: &url}).Build()
}

// ---------------------------------------------------------------------------
// ShortenURL: паритет с HTTP-эндпоинтом POST /api/shorten
// ---------------------------------------------------------------------------

// TestShortenURLAnonymousIssuesNewUser — анонимный вызов: перехватчик создаёт
// пользователя, выдаёт токен в заголовке authorization ответа, сервис получает
// именно этот userID, аудит фиксирует shorten-событие.
func TestShortenURLAnonymousIssuesNewUser(t *testing.T) {
	s := startStack(t)

	// CheckUserExists при анонимном вызове не вызывается (ветка issueNewUser);
	// на случай дефекта — безобидный возврат, чтобы неверный путь уронил тест
	// чистой проверкой, а не паникой всего процесса.
	s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(false, nil).Maybe()
	s.svc.EXPECT().CreateUser(mock.Anything).Return(testUserID, nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", testUserID).Return("abc123xyz", nil).Once()

	var header metadata.MD
	resp, err := s.client.ShortenURL(context.Background(), urlReq(t, "https://example.com"), grpc.Header(&header))
	require.NoError(t, err)
	assert.Equal(t, testBaseURL+"/abc123xyz", resp.GetResult())

	issued := header.Get("authorization")
	require.Len(t, issued, 1, "анонимному клиенту выдаётся токен в заголовке ответа")
	got, perr := auth.ParseUserIDJWT(issued[0], []byte(testSigningKey))
	require.NoError(t, perr)
	assert.Equal(t, testUserID, got, "токен в ответе соответствует пользователю, выданному сервису")

	assert.Zero(t, callsOf(t, &s.svc.Mock, "CheckUserExists"), "анонимный вызов не проверяет пользователя")

	events := s.auditLog.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, audit.ActionShorten, events[0].Action)
	assert.Equal(t, testUserID, events[0].UserID)
	assert.Equal(t, "https://example.com", events[0].URL)
	assert.NotZero(t, events[0].TS)
}

// TestShortenURLKnownUserSkipsReissue — валидный токен существующего пользователя:
// путь без перевыпуска, заголовок authorization ответа пустой (токен остаётся
// у клиента), userID пробрасывается в сервис.
func TestShortenURLKnownUserSkipsReissue(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", testUserID).Return("abc123xyz", nil).Once()

	var header metadata.MD
	resp, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"), grpc.Header(&header))
	require.NoError(t, err)
	assert.Equal(t, testBaseURL+"/abc123xyz", resp.GetResult())

	assert.Empty(t, header.Get("authorization"), "токен известного пользователя не перевыпускается")

	events := s.auditLog.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, testUserID, events[0].UserID)
}

// TestShortenURLInvalidArgument — невалидный URL: codes.InvalidArgument,
// сервис не вызывается, аудит не эмитится (зеркально HTTP 400).
func TestShortenURLInvalidArgument(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	// Генерация не должна вызываться: если вызовется — RPC «успешно»
	// завершится, и провалится проверка кода/числа вызовов ниже.
	s.svc.EXPECT().GenerateAndStore(mock.Anything, mock.Anything, mock.Anything).Return("x", nil).Maybe()

	_, err := s.client.ShortenURL(ctx, urlReq(t, "not-a-url"))
	st := requireCode(t, err, codes.InvalidArgument)
	assert.Equal(t, "url отсутствует или не является корректным URL", st.Message())

	assert.Zero(t, callsOf(t, &s.svc.Mock, "GenerateAndStore"), "невалидный URL не доходит до сервиса")
	assert.Empty(t, s.auditLog.snapshot(), "аудит на 400 не эмитится")
}

// TestShortenURLConflictWithDetails — конфликт: код AlreadyExists, в деталях
// статуса URLAlreadyExists с короткой ссылкой уже существующей записи
// (rich error model вместо тела HTTP 409), аудит фиксирует конфликт как
// успешную обработку.
func TestShortenURLConflictWithDetails(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	// Сервис на конфликте возвращает существующий токен первым значением
	// (зеркально internal/service.GenerateAndStore) — хендлер собирает
	// деталь ошибки именно из него.
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", testUserID).
		Return("oldtoken", service.NewErrOriginalURLExists("oldtoken", "https://example.com")).Once()

	_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"))
	st := requireCode(t, err, codes.AlreadyExists)
	assert.Equal(t, "URL уже сокращён ранее", st.Message())

	var detail *api.URLAlreadyExists
	found := false
	for _, d := range st.Details() {
		if ex, ok := d.(*api.URLAlreadyExists); ok {
			detail, found = ex, true
		}
	}
	require.True(t, found, "детали AlreadyExists должны содержать URLAlreadyExists")
	assert.Equal(t, testBaseURL+"/oldtoken", detail.GetShortUrl(), "короткая ссылка существующей записи не теряется")

	events := s.auditLog.snapshot()
	require.Len(t, events, 1, "конфликт считается успешной обработкой и для аудита")
	assert.Equal(t, audit.ActionShorten, events[0].Action)
	assert.Equal(t, testUserID, events[0].UserID)
	assert.Equal(t, "https://example.com", events[0].URL)
}

// TestShortenURLServiceError — прочая ошибка сервиса: codes.Internal,
// аудит не эмитится.
func TestShortenURLServiceError(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", testUserID).
		Return("", errors.New("boom")).Once()

	_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"))
	requireCode(t, err, codes.Internal)
	assert.Empty(t, s.auditLog.snapshot())
}

// ---------------------------------------------------------------------------
// ExpandURL: публичный метод, паритет с GET /<id>
// ---------------------------------------------------------------------------

// TestExpandURLPublic — раскрытие без заголовка authorization: перехватчик
// аутентификации не действует (ни CreateUser, ни CheckUserExists), аудит
// фиксирует follow-событие с пустым userID.
func TestExpandURLPublic(t *testing.T) {
	s := startStack(t)

	// Оба аутентификационных вызова не должны произойти; на случай дефекта
	// — безобидные возвраты и явные проверки числа вызовов.
	s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(true, nil).Maybe()
	s.svc.EXPECT().CreateUser(mock.Anything).Return("phantom", nil).Maybe()
	s.svc.EXPECT().Resolve(mock.Anything, "abc123").Return("https://example.com", nil).Once()

	resp, err := s.client.ExpandURL(context.Background(), (&api.URLExpandRequest_builder{Id: ptr("abc123")}).Build())
	require.NoError(t, err)
	assert.Equal(t, "https://example.com", resp.GetResult())

	assert.Zero(t, callsOf(t, &s.svc.Mock, "CreateUser"), "публичный метод не регистрирует пользователей")
	assert.Zero(t, callsOf(t, &s.svc.Mock, "CheckUserExists"), "публичный метод не проверяет пользователей")

	events := s.auditLog.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, audit.ActionFollow, events[0].Action)
	assert.Empty(t, events[0].UserID, "follow-событие без аутентификации — с пустым ID")
	assert.Equal(t, "https://example.com", events[0].URL)
}

// TestExpandURLErrors — ошибки раскрытия: не найден (NotFound «URL не
// зарегистрирован»), удалён (NotFound с текстом про удаление — отдельного
// кода для HTTP 410 в gRPC нет), невалидный токен (InvalidArgument без
// вызова сервиса).
func TestExpandURLErrors(t *testing.T) {
	t.Run("токен не найден", func(t *testing.T) {
		s := startStack(t)
		s.svc.EXPECT().Resolve(mock.Anything, "abc123").
			Return("", service.NewErrTokenNotFound("abc123")).Once()

		_, err := s.client.ExpandURL(context.Background(), (&api.URLExpandRequest_builder{Id: ptr("abc123")}).Build())
		st := requireCode(t, err, codes.NotFound)
		assert.Equal(t, "URL не зарегистрирован", st.Message())
	})

	t.Run("токен удалён", func(t *testing.T) {
		s := startStack(t)
		s.svc.EXPECT().Resolve(mock.Anything, "abc123").
			Return("", service.NewErrTokenIsDeleted("abc123")).Once()

		_, err := s.client.ExpandURL(context.Background(), (&api.URLExpandRequest_builder{Id: ptr("abc123")}).Build())
		st := requireCode(t, err, codes.NotFound)
		assert.Equal(t, "Токен abc123 удален", st.Message(), "текст зеркален HTTP-ответу на удалённую ссылку")
	})

	t.Run("невалидный токен", func(t *testing.T) {
		s := startStack(t)
		// Resolve не должен вызываться до валидации base62.
		s.svc.EXPECT().Resolve(mock.Anything, mock.Anything).Return("x", nil).Maybe()

		_, err := s.client.ExpandURL(context.Background(), (&api.URLExpandRequest_builder{Id: ptr("abc-123")}).Build())
		requireCode(t, err, codes.InvalidArgument)
		assert.Zero(t, callsOf(t, &s.svc.Mock, "Resolve"), "невалидный токен не доходит до сервиса")
	})
}

// ---------------------------------------------------------------------------
// ListUserURLs: паритет с GET /api/user/urls
// ---------------------------------------------------------------------------

// TestListUserURLsSuccess — список пользователя: элементы с префиксом baseURL,
// порядок сохранён.
func TestListUserURLsSuccess(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().ListUserURLs(mock.Anything, testUserID).Return(model.UserURLsRes{
		{ShortURL: "short1", OriginalURL: "https://a.example"},
		{ShortURL: "short2", OriginalURL: "https://b.example"},
	}, nil).Once()

	resp, err := s.client.ListUserURLs(ctx, &emptypb.Empty{})
	require.NoError(t, err)

	got := resp.GetUrl()
	require.Len(t, got, 2)
	assert.Equal(t, testBaseURL+"/short1", got[0].GetShortUrl())
	assert.Equal(t, "https://a.example", got[0].GetOriginalUrl())
	assert.Equal(t, testBaseURL+"/short2", got[1].GetShortUrl())
	assert.Equal(t, "https://b.example", got[1].GetOriginalUrl())
}

// TestListUserURLsEmpty — пустой список передаётся пустым полем url
// (аналог HTTP 204 без тела), без ошибки.
func TestListUserURLsEmpty(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().ListUserURLs(mock.Anything, testUserID).Return(model.UserURLsRes(nil), nil).Once()

	resp, err := s.client.ListUserURLs(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Empty(t, resp.GetUrl())
}

// TestListUserURLsServiceError — ошибка списка: codes.Internal.
func TestListUserURLsServiceError(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().ListUserURLs(mock.Anything, testUserID).Return(nil, errors.New("boom")).Once()

	_, err := s.client.ListUserURLs(ctx, &emptypb.Empty{})
	requireCode(t, err, codes.Internal)
}

// ---------------------------------------------------------------------------
// Аутентификация: таблица решений перехватчика
// ---------------------------------------------------------------------------

// TestAuthUnknownUserRejected — валидный токен неизвестного пользователя:
// codes.Unauthenticated, аудит не эмитится, сервис сокращения не вызывается.
func TestAuthUnknownUserRejected(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, "user-ghost"))

	s.svc.EXPECT().CheckUserExists(mock.Anything, "user-ghost").Return(false, nil).Once()
	// Если перехватчик ошибочно пропустит запрос — «успешный» путь уронит
	// проверки ниже, а не весь процесс.
	s.svc.EXPECT().CreateUser(mock.Anything).Return("phantom", nil).Maybe()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, mock.Anything, mock.Anything).Return("x", nil).Maybe()

	_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"))
	st := requireCode(t, err, codes.Unauthenticated)
	assert.Equal(t, "неизвестный пользователь", st.Message())

	assert.Zero(t, callsOf(t, &s.svc.Mock, "CreateUser"), "отказ аутентификации не создаёт пользователя")
	assert.Zero(t, callsOf(t, &s.svc.Mock, "GenerateAndStore"), "отказ аутентификации не доходит до сервиса")
	assert.Empty(t, s.auditLog.snapshot())
}

// TestAuthEmptyUserIDRejected — валидный токен без ID пользователя (аналог
// пустой cookie): codes.Unauthenticated, проверка хранилища не выполняется.
func TestAuthEmptyUserIDRejected(t *testing.T) {
	s := startStack(t)
	ctx := ctxWithToken(context.Background(), signToken(t, ""))

	s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(true, nil).Maybe()
	s.svc.EXPECT().CreateUser(mock.Anything).Return("phantom", nil).Maybe()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, mock.Anything, mock.Anything).Return("x", nil).Maybe()

	_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"))
	st := requireCode(t, err, codes.Unauthenticated)
	assert.Equal(t, "токен не содержит ID пользователя", st.Message())

	assert.Zero(t, callsOf(t, &s.svc.Mock, "CheckUserExists"), "пустой ID не доходит до проверки хранилища")
	assert.Zero(t, callsOf(t, &s.svc.Mock, "GenerateAndStore"))
}

// TestAuthStorageErrors — ошибки хранилища при аутентификации
// мапятся в codes.Internal до вызова хендлера.
func TestAuthStorageErrors(t *testing.T) {
	t.Run("ошибка проверки пользователя", func(t *testing.T) {
		s := startStack(t)
		ctx := ctxWithToken(context.Background(), signToken(t, testUserID))

		s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(false, errors.New("boom")).Once()
		s.svc.EXPECT().GenerateAndStore(mock.Anything, mock.Anything, mock.Anything).Return("x", nil).Maybe()

		_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"))
		requireCode(t, err, codes.Internal)
		assert.Zero(t, callsOf(t, &s.svc.Mock, "GenerateAndStore"))
	})

	t.Run("ошибка создания пользователя", func(t *testing.T) {
		s := startStack(t)

		s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(false, nil).Maybe()
		s.svc.EXPECT().CreateUser(mock.Anything).Return("", errors.New("boom")).Once()

		var header metadata.MD
		_, err := s.client.ShortenURL(context.Background(), urlReq(t, "https://example.com"), grpc.Header(&header))
		requireCode(t, err, codes.Internal)
		assert.Empty(t, header.Get("authorization"), "токен не выдаётся при неудаче регистрации")
	})
}

// TestAuthInvalidTokenReissued — невалидный токен зеркально невалидной cookie:
// создаётся новый пользователь, выдаётся новый токен, обработка продолжается.
func TestAuthInvalidTokenReissued(t *testing.T) {
	s := startStack(t)
	// «Мусорный» токен: ParseUserIDJWT вернёт ErrTokenInvalid.
	ctx := ctxWithToken(context.Background(), "not-a-jwt")

	s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(false, nil).Maybe()
	s.svc.EXPECT().CreateUser(mock.Anything).Return("user-2", nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", "user-2").Return("abc123xyz", nil).Once()

	var header metadata.MD
	_, err := s.client.ShortenURL(ctx, urlReq(t, "https://example.com"), grpc.Header(&header))
	require.NoError(t, err)

	issued := header.Get("authorization")
	require.Len(t, issued, 1, "после невалидного токена выдаётся новый")
	got, perr := auth.ParseUserIDJWT(issued[0], []byte(testSigningKey))
	require.NoError(t, perr)
	assert.Equal(t, "user-2", got)
}

// ---------------------------------------------------------------------------
// Логирование
// ---------------------------------------------------------------------------

// TestLoggingInterceptor — зеркальность logger.WithLogging: две записи Info
// на успешный вызов (uri — полный метод, status — численный код, size —
// protobuf-размер) и третья с ошибкой при неудаче.
func TestLoggingInterceptor(t *testing.T) {
	s := startStack(t)

	// Ожидания регистрируются ДО обоих вызовов. testify подбирает первое
	// подходящее ожидание в порядке регистрации: catch-all с mock.Anything,
	// зарегистрированный раньше точного ожидания, перехватил бы вызов и
	// вернул бы не то значение.
	//
	// Catch-all нет сознательно: неожиданный вызов сервиса поднял бы панику
	// всего тестового процесса, но сценарий здесь невозможен по построению —
	// токен выпущен этим же сервером с тем же ключом подписи.
	//
	// URL второго вызова отличается от первого: два одинаковых matcher'а
	// GenerateAndStore с .Once() в testify не работают — второй вызов
	// совпал бы с первым (уже исчерпанным) ожиданием и поднял панику.
	s.svc.EXPECT().CreateUser(mock.Anything).Return(testUserID, nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.com", testUserID).Return("abc123xyz", nil).Once()
	s.svc.EXPECT().CheckUserExists(mock.Anything, testUserID).Return(true, nil).Once()
	s.svc.EXPECT().GenerateAndStore(mock.Anything, "https://example.org", testUserID).Return("", errors.New("boom")).Once()

	var header metadata.MD
	_, err := s.client.ShortenURL(context.Background(), urlReq(t, "https://example.com"), grpc.Header(&header))
	require.NoError(t, err)

	// Второй вызов — с тем же токеном, сервис возвращает ошибку.
	issued := header.Get("authorization")
	require.Len(t, issued, 1)
	ctx := ctxWithToken(context.Background(), issued[0])
	_, err = s.client.ShortenURL(ctx, urlReq(t, "https://example.org"))
	require.Error(t, err)

	incoming := s.logs.FilterMessage("входящий запрос").All()
	require.Len(t, incoming, 2, "два вызова — две записи о входящих запросах")
	for _, e := range incoming {
		assert.Equal(t, api.ShortenerService_ShortenURL_FullMethodName, e.ContextMap()["uri"])
	}

	answers := s.logs.FilterMessage("ответ сервера").All()
	require.Len(t, answers, 2, "по записи «ответ сервера» на каждый вызов")
	// zap.Int хранит значение с типом zapcore.Int64Type, поэтому ContextMap
	// observer'а возвращает int64, а не int.
	assert.Equal(t, int64(codes.OK), answers[0].ContextMap()["status"], "первый вызов успешен")
	size, ok := answers[0].ContextMap()["size"].(int64)
	require.True(t, ok, "размер ответа — целое число")
	assert.Positive(t, size, "protobuf-сообщение ответа не пусто")
	assert.Equal(t, int64(codes.Internal), answers[1].ContextMap()["status"], "второй вызов завершился Internal")

	failed := s.logs.FilterMessage("ответ сервера: ошибка").All()
	require.Len(t, failed, 1, "ошибка ответа логируется отдельной записью")
	require.Contains(t, failed[0].ContextMap(), "error", "в записи об ошибке есть поле error")
}

// ---------------------------------------------------------------------------
// Конкурентность
// ---------------------------------------------------------------------------

// TestConcurrentAnonymousCalls — параллельные анонимные вызовы под нагрузкой:
// каждый клиент получает свой токен и свой userID, события аудита не
// перемешиваются. Проверяет машинерию перехватчиков и коллектора аудита без
// межпоточных состояний (моки testify потокобезопасны).
//
// Порядок CreateUser-вызовов не обязан совпадать с порядком воркеров — он
// фиксируется в том порядке, в котором запросы дошли до сервера, поэтому
// связка «ответ ↔ сервисный вызов» проверяется не по индексу воркера, а по
// URL запроса: он уникален у каждого воркера, и мок записывает userID,
// выданный сервису, в отображение по URL. Воркер сверяет userID из своего
// токена с userID того же самого сервисного вызова.
func TestConcurrentAnonymousCalls(t *testing.T) {
	s := startStack(t)

	const workers = 16
	var seq atomic.Int32
	var mu sync.Mutex
	idsByURL := make(map[string]string, workers)

	s.svc.EXPECT().CheckUserExists(mock.Anything, mock.Anything).Return(false, nil).Maybe()
	// Run исполняется под блокировкой вызова,
	// ReturnArguments читается сразу после него —
	// под той же блокировкой, поэтому вызовы не перемешиваются.
	var createUserCall *mock.Call
	createUserCall = s.svc.EXPECT().CreateUser(mock.Anything).Times(workers).
		Run(func(args mock.Arguments) {
			id := fmt.Sprintf("user-%02d", int(seq.Add(1))-1)
			createUserCall.ReturnArguments = []interface{}{id, nil}
		}).Return("", nil)

	var genCall *mock.Call
	genCall = s.svc.EXPECT().GenerateAndStore(mock.Anything, mock.Anything, mock.Anything).Times(workers).
		Run(func(args mock.Arguments) {
			longURL, userID := args.String(1), args.String(2)
			mu.Lock()
			idsByURL[longURL] = userID
			mu.Unlock()
			// Токен короткой ссылки совпадает с URL запроса; для проверки
			// связки он не нужен — воркер знает свой URL напрямую.
			genCall.ReturnArguments = []interface{}{longURL, nil}
		}).Return("", nil)

	type outcome struct {
		userID string
		err    error
	}
	results := make([]outcome, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			var header metadata.MD
			_, err := s.client.ShortenURL(context.Background(),
				urlReq(t, fmt.Sprintf("https://example.com/%02d", n)), grpc.Header(&header))
			if err != nil {
				results[n] = outcome{err: err}
				return
			}
			issued := header.Get("authorization")
			if len(issued) != 1 {
				results[n] = outcome{err: fmt.Errorf("токенов в ответе: %d", len(issued))}
				return
			}
			uid, perr := auth.ParseUserIDJWT(issued[0], []byte(testSigningKey))
			results[n] = outcome{userID: uid, err: perr}
		}(i)
	}
	wg.Wait()

	// После wg.Wait конкурентный доступ к результатам и отображению закончен:
	// happens-after установлен WaitGroup, дополнительная синхронизация не нужна.
	for i, r := range results {
		require.NoError(t, r.err, "воркер %d", i)
		url := fmt.Sprintf("https://example.com/%02d", i)
		svcUser, ok := idsByURL[url]
		require.True(t, ok, "воркер %d: сервис получил его запрос", i)
		assert.Equal(t, svcUser, r.userID, "воркер %d: userID из токена совпадает с userID того же сервисного вызова", i)
	}

	assert.Len(t, idsByURL, workers, "каждый запрос дошёл до сервиса с уникальным URL")
	assert.Zero(t, callsOf(t, &s.svc.Mock, "CheckUserExists"))

	events := s.auditLog.snapshot()
	require.Len(t, events, workers, "каждый успешный вызов эмитит ровно одно событие")
	seen := make(map[string]bool, workers)
	for _, e := range events {
		assert.Equal(t, audit.ActionShorten, e.Action)
		assert.True(t, strings.HasPrefix(e.URL, "https://example.com/"), "URL события соответствует запросу: %q", e.URL)
		seen[e.UserID] = true
	}
	assert.Len(t, seen, workers, "все userID различны")
}
