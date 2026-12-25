// package grpc_test — wire-интеграционные тесты: HTTP- и gRPC-транспорты
// поверх одного экземпляра сервиса и одного хранилища.
//
// В отличие от bufconn_test.go, где сервисный слой — mockery-моки, здесь
// работает реальный service.Shortener над repository.NewLocalStorage().
// Проверяется главный архитектурный тезис gRPC-миграции: транспорты
// взаимозаменяемы, ключевой ресурс (сервис и хранилище) один, скрытой
// асимметрии между HTTP и gRPC нет.
//
// Транспорт HTTP — httptest.NewServer с реальным handler.NewRouter
// (полная цепочка middleware: логирование, gzip, cookie-аутентификация);
// транспорт gRPC — bufconn с реальной цепочкой перехватчиков (логирование,
// аутентификация). В обоих случаях проверяется реальный wire-формат.
//
// Вспомогательные типы этого файла намеренно названы с префиксом
// integration*: bufconn_test.go живёт в том же пакете grpc_test, и его
// хелперы (auditCollector, ctxWithToken, константы) переиспользуются
// напрямую — без дублирования.
package grpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/m-j-majevsky/url-shortener/internal/audit"
	grpcapi "github.com/m-j-majevsky/url-shortener/internal/grpc"

	"github.com/m-j-majevsky/url-shortener/api"
	"github.com/m-j-majevsky/url-shortener/internal/config"
	"github.com/m-j-majevsky/url-shortener/internal/handler"
	"github.com/m-j-majevsky/url-shortener/internal/model"
	"github.com/m-j-majevsky/url-shortener/internal/repository"
	"github.com/m-j-majevsky/url-shortener/internal/service"
)

// testCookieName — имя cookie HTTP-транспорта (дефолт конфигурации); по нему
// из cookie-хранилища клиента извлекается JWT — он же токен gRPC metadata
// authorization (контракт: сырой JWT без префикса Bearer).
const testCookieName = "user_id_jwt"

// integrationStack — собранный wire-стек: один экземпляр service.Shortener
// поверх локального хранилища, к которому подключены оба транспорта.
// HTTP-клиент создаётся по тесту: cookie-хранилище привязано к клиенту,
// как браузер — к своей сессии.
type integrationStack struct {
	httpSrv    *httptest.Server
	grpcClient api.ShortenerServiceClient
	svc        *service.Shortener
	storage    *repository.LocalStorage
	auditLog   *auditCollector // общий приёмник аудита обоих транспортов
}

// startIntegrationStack собирает стек под тест. Остановка — в Cleanup:
// сначала HTTP-сервер, затем клиент и gRPC-сервер (Stop, не GracefulStop —
// вызовов в полёте к этому моменту нет), затем закрытие очереди удалений
// сервиса (процессор дочитает канал, доведёт накопленный батч до хранилища
// и завершится).
func startIntegrationStack(t *testing.T) *integrationStack {
	t.Helper()

	cfg := config.ApplicationConfig{
		TargetBaseURL:    testBaseURL,
		SigningKey:       []byte(testSigningKey),
		CookieUserIDName: testCookieName,
		CookieUserIDTTL:  time.Hour,
	}

	storage := repository.NewLocalStorage()
	svcCfg := service.DefaultShortenerConfig()
	// Удаления асинхронные — батч в 1 элемент и короткий таймаут,
	// чтобы процессор скидывал запись в хранилище сразу после DELETE.
	svcCfg.DeletionBatchSize = 1
	svcCfg.DeletionQueueFlushTimeout = 50 * time.Millisecond
	svcCfg.Storage = storage
	svc, err := service.NewShortener(svcCfg)
	require.NoError(t, err)

	// Процессор удалений: стартует один раз на стек, останавливается в Cleanup
	// (StopItemsDeletionProcessor уже в Cleanup — он закроет очередь,
	// процессор дочитает её, доведёт запись до хранилища и завершится).
	go svc.StartItemsDeletionProcessor(context.Background())

	collector := &auditCollector{}

	// HTTP-транспорт: реальный роутер над тем же сервисом.
	router := handler.NewRouter(handler.NewRouterParams(cfg, svc, collector, nil))
	ts := httptest.NewServer(router)

	// gRPC-транспорт: реальный сервер с перехватчиками над тем же сервисом.
	gHandler := grpcapi.NewShortenerServer(grpcapi.NewShortenerServerParams(cfg, svc, collector, nil))
	srv := grpcapi.NewServer(grpcapi.NewServerParams(cfg, gHandler, svc, nil))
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

	// Единый Cleanup в порядке, принятом в main: сначала HTTP-сервер,
	// затем клиент и gRPC-сервер, затем закрытие очереди удалений сервиса.
	t.Cleanup(func() {
		ts.Close()
		conn.Close()
		srv.Stop()
		svc.StopItemsDeletionProcessor()
	})

	return &integrationStack{
		httpSrv:    ts,
		grpcClient: api.NewShortenerServiceClient(conn),
		svc:        svc,
		storage:    storage,
		auditLog:   collector,
	}
}

// newClient — HTTP-клиент теста с cookie-хранилищем: cookie выдаётся
// CookieMiddleware'ом автоматически, как браузеру, и уходит в последующие
// запросы без ручной подстановки. Редиректы не следуются.
func (st *integrationStack) newClient(t *testing.T) *http.Client {
	t.Helper()

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// shorten сокращает longURL через HTTP-транспорт (POST /api/shorten) и
// возвращает статус и поле result тела ответа — полную короткую ссылку
// с baseURL конфигурации.
func (st *integrationStack) shorten(t *testing.T, client *http.Client, longURL string) (int, string) {
	t.Helper()

	body, err := json.Marshal(model.ShortenReq{URL: longURL})
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, st.httpSrv.URL+"/api/shorten", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(handler.ContentType, handler.AppJSON)

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if resp.StatusCode != http.StatusCreated {
		return resp.StatusCode, string(raw)
	}

	var res model.ShortenRes
	require.NoError(t, json.Unmarshal(raw, &res), "тело ответа: %s", raw)
	return resp.StatusCode, res.Result
}

// authCookie возвращает значение cookie с JWT, выданной HTTP-транспортом
// данному клиенту. Это тот же сырой JWT, который gRPC-транспорт принимает
// в metadata authorization: проверка кросс-транспортной аутентификации
// без подделки идентификаторов.
func (st *integrationStack) authCookie(t *testing.T, client *http.Client) string {
	t.Helper()

	u, err := url.Parse(st.httpSrv.URL)
	require.NoError(t, err)
	for _, c := range client.Jar.Cookies(u) {
		if c.Name == testCookieName {
			return c.Value
		}
	}
	t.Fatal("cookie с JWT не найдена у клиента")
	return ""
}

// TestWireShortenHTTPReadGRPC — sanity-тест каркаса: сокращение через HTTP,
// чтение и список ссылок через gRPC — поверх одного сервиса и одного
// хранилища.
func TestWireShortenHTTPReadGRPC(t *testing.T) {
	st := startIntegrationStack(t)
	client := st.newClient(t)

	longURL := "https://example.com"
	code, result := st.shorten(t, client, longURL)
	require.Equal(t, http.StatusCreated, code, "анонимное сокращение через HTTP")
	require.True(t, strings.HasPrefix(result, testBaseURL+"/"), "неожиданный result: %s", result)

	token := strings.TrimPrefix(result, testBaseURL+"/")
	require.NotEmpty(t, token)

	// 1. gRPC-транспорт видит ссылку, созданную HTTP-транспортом:
	// публичный ExpandURL возвращает исходный URL по токену.
	exp, err := st.grpcClient.ExpandURL(context.Background(),
		(&api.URLExpandRequest_builder{Id: &token}).Build())
	require.NoError(t, err)
	assert.Equal(t, longURL, exp.GetResult(),
		"ExpandURL возвращает исходный URL ссылки, созданной через HTTP")

	// 2. Кросс-транспортная аутентификация: сырой JWT из cookie HTTP-транспорта
	// работает как metadata authorization gRPC-транспорта — тот же пользователь
	// видит свой список через другой транспорт.
	jwtCookie := st.authCookie(t, client)
	list, err := st.grpcClient.ListUserURLs(ctxWithToken(context.Background(), jwtCookie), &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, list.GetUrl(), 1,
		"список пользователя, созданного HTTP-транспортом, виден gRPC-транспорту")
	assert.Equal(t, result, list.GetUrl()[0].GetShortUrl(),
		"короткая ссылка в списке совпадает с выданной HTTP-транспортом")
	assert.Equal(t, longURL, list.GetUrl()[0].GetOriginalUrl())
}

// ---------------------------------------------------------------------------
// Полный кросс-транспортный сценарий
// ---------------------------------------------------------------------------

// clientWithToken — HTTP-клиент с заранее подсунутой cookie-идентификацией:
// токен выдан gRPC-транспортом, а клиент HTTP с ним живёт, как браузер,
// получивший Set-Cookie от другого приложения в той же сессии.
func (st *integrationStack) clientWithToken(t *testing.T, token string) *http.Client {
	t.Helper()

	client := st.newClient(t)
	u, err := url.Parse(st.httpSrv.URL)
	require.NoError(t, err)
	client.Jar.SetCookies(u, []*http.Cookie{{Name: testCookieName, Value: token}})
	return client
}

// shortenGRPCAnonymous — анонимное сокращение через gRPC: возвращает короткую
// ссылку и выданный в заголовке authorization сырой JWT.
func (st *integrationStack) shortenGRPCAnonymous(t *testing.T, longURL string) (string, string) {
	t.Helper()

	var header metadata.MD
	resp, err := st.grpcClient.ShortenURL(context.Background(),
		(&api.URLShortenRequest_builder{Url: &longURL}).Build(), grpc.Header(&header))
	require.NoError(t, err)
	issued := header.Get("authorization")
	require.Len(t, issued, 1, "gRPC-транспорт выдаёт токен анонимному клиенту")
	return resp.GetResult(), issued[0]
}

// TestWireShortenGRPCReadHTTP — обратное направление к sanity-тесту:
// ссылка создана gRPC-транспортом, HTTP-транспорт с той же идентичностью
// (cookie из выданного JWT) видит её и в редиректе, и в списке пользователя.
// Аудит: shorten-событие gRPC-транспорта и follow-событие HTTP-резолва.
func TestWireShortenGRPCReadHTTP(t *testing.T) {
	st := startIntegrationStack(t)

	longURL := "https://grpc-origin.example"
	result, token := st.shortenGRPCAnonymous(t, longURL)
	require.True(t, strings.HasPrefix(result, testBaseURL+"/"))

	// HTTP-клиент с cookie-идентичностью gRPC-пользователя.
	client := st.clientWithToken(t, token)

	// 1. Редирект по ссылке, созданной через gRPC.
	resp, err := client.Get(st.httpSrv.URL + "/" + strings.TrimPrefix(result, testBaseURL+"/"))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	require.Equal(t, longURL, resp.Header.Get("Location"),
		"HTTP-редирект ведёт на исходный URL ссылки, созданной через gRPC")

	// 2. Список пользователя через HTTP видит ссылку, созданную через gRPC.
	resp, err = client.Get(st.httpSrv.URL + "/api/user/urls")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	// 3. Аудит: shorten-событие с userID gRPC-клиента, follow-событие
	// HTTP-резолва с пустым userID (GET /{token} не идентифицирует пользователя).
	events := st.auditLog.snapshot()
	require.Len(t, events, 2, "shorten (gRPC) + follow (HTTP resolve)")
	assert.Equal(t, audit.ActionShorten, events[0].Action)
	assert.Equal(t, longURL, events[0].URL)
	assert.Equal(t, audit.ActionFollow, events[1].Action)
	assert.Equal(t, longURL, events[1].URL)
	assert.Empty(t, events[1].UserID, "follow-событие не содержит userID")
}

// TestWireConflictAcrossTransports — конфликт уникальности виден обоим
// транспортам в обе стороны: короткая ссылка существующей записи приходит
// и в HTTP-теле 409, и в детали URLAlreadyExists gRPC-ошибки.
func TestWireConflictAcrossTransports(t *testing.T) {
	st := startIntegrationStack(t)

	longURL := "https://conflict.example"

	// Пользователь A сокращает URL через HTTP.
	clientA := st.newClient(t)
	codeA, resultA := st.shorten(t, clientA, longURL)
	require.Equal(t, http.StatusCreated, codeA)

	// Пользователь B (анонимный gRPC) пытается сократить тот же URL:
	// AlreadyExists с деталью URLAlreadyExists — короткой ссылкой записи A.
	_, err := st.grpcClient.ShortenURL(context.Background(),
		(&api.URLShortenRequest_builder{Url: &longURL}).Build())
	stB := requireCode(t, err, codes.AlreadyExists)
	require.NotEmpty(t, stB.Details(), "конфликт gRPC несёт деталь ошибки")
	detail, ok := stB.Details()[0].(*api.URLAlreadyExists)
	require.True(t, ok, "деталь должна быть URLAlreadyExists, получено: %T", stB.Details()[0])
	assert.Equal(t, resultA, detail.GetShortUrl(),
		"gRPC-деталь содержит короткую ссылку существующей записи")

	// Обратное направление: пользователь A повторяет URL через HTTP — 409
	// с той же короткой ссылкой в теле.
	codeA2, bodyA2 := st.shorten(t, clientA, longURL)
	require.Equal(t, http.StatusConflict, codeA2)
	var conflictRes model.ShortenRes
	require.NoError(t, json.Unmarshal([]byte(bodyA2), &conflictRes))
	assert.Equal(t, resultA, conflictRes.Result, "HTTP 409 содержит короткую ссылку существующей записи")

	// Аудит: три shorten-события — создание (HTTP, userID A), конфликт
	// (gRPC, userID B — перехватчик выдал анонимному клиенту новый токен)
	// и конфликт повторного запроса (HTTP, снова userID A). Конфликт
	// аудируется обоими транспортами одинаково — это часть паритета.
	events := st.auditLog.snapshot()
	require.Len(t, events, 3,
		"создание + два конфликта (gRPC и HTTP) — все попадают в аудит")
	for _, e := range events {
		assert.Equal(t, audit.ActionShorten, e.Action)
		assert.Equal(t, longURL, e.URL, "каждое событие — про тот же URL")
	}
	assert.Equal(t, events[0].UserID, events[2].UserID,
		"повторный 409 через HTTP аудируется с userID того же пользователя")
	assert.NotEqual(t, events[0].UserID, events[1].UserID,
		"gRPC-конфликт аудируется с userID нового анонимного клиента")

}

// TestWireDeleteVisibleAcrossTransports — удаление через HTTP видно обоим
// транспортам: после DELETE /api/user/urls gRPC ExpandURL отвечает NotFound
// с пометкой об удалении, HTTP-резолв — 410 Gone.
func TestWireDeleteVisibleAcrossTransports(t *testing.T) {
	st := startIntegrationStack(t)
	client := st.newClient(t)

	code, result := st.shorten(t, client, "https://delete.example")
	require.Equal(t, http.StatusCreated, code)
	token := strings.TrimPrefix(result, testBaseURL+"/")

	// DELETE /api/user/urls: 202 — постановка в асинхронную очередь.
	delBody, err := json.Marshal(model.TokensToMarkDeleted{token})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodDelete, st.httpSrv.URL+"/api/user/urls",
		bytes.NewReader(delBody))
	require.NoError(t, err)
	req.Header.Set(handler.ContentType, handler.AppJSON)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode, "удаление принимается асинхронно")

	// Ждём, пока процессор доведёт запись до хранилища (flush по батчу в 1 элемент).
	require.Eventually(t, func() bool {
		_, rerr := st.svc.Resolve(context.Background(), token)
		var etid *service.ErrTokenIsDeleted
		return errors.As(rerr, &etid)
	}, 5*time.Second, 10*time.Millisecond, "процессор удалений не отметил токен удалённым за 5 секунд")

	// gRPC: ExpandURL по удалённому токену — NotFound с пометкой об удалении.
	_, gerr := st.grpcClient.ExpandURL(context.Background(),
		(&api.URLExpandRequest_builder{Id: &token}).Build())
	stDel := requireCode(t, gerr, codes.NotFound)
	assert.Contains(t, stDel.Message(), "удален",
		"gRPC-код один для «не найдено» и «удалено», текст различает сценарии")

	// HTTP: тот же токен — 410 Gone.
	resp, err = client.Get(st.httpSrv.URL + "/" + token)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusGone, resp.StatusCode, "HTTP различает «не найдено» (400) и «удалено» (410)")
}
