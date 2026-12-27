// Тесты структурных правок main: bind-фаза до старта серверов,
// общий путь остановки при сбое транспорта и код выхода 1.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"

	"github.com/m-j-majevsky/url-shortener/internal/audit"
	"github.com/m-j-majevsky/url-shortener/internal/crypto"
	"github.com/m-j-majevsky/url-shortener/internal/repository"
	"github.com/m-j-majevsky/url-shortener/internal/service"
)

// closerObserver — заглушка приёмника аудита: реализует Observer и io.Closer,
// запоминает факт закрытия. Служит проверяемым свидетельством того, что
// closeAuditSinks отработал в составе shutdownStage.run.
type closerObserver struct {
	mu     sync.Mutex
	closed bool
}

func (c *closerObserver) Send(_ audit.AuditEvent) error { return nil }

func (c *closerObserver) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *closerObserver) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// newTestService собирает минимально валидный Shortener для тестов остановки:
// хранилище — LocalStorage, генератор — системный криптогенератор,
// остальные параметры — как в DefaultShortenerConfig, но с малой очередью.
func newTestService(t *testing.T) *service.Shortener {
	t.Helper()
	svc, err := service.NewShortener(service.ShortenerConfig{
		Storage:                   repository.NewLocalStorage(),
		RandProv:                  crypto.CryptoRandProvider{},
		MinTokenLength:            6,
		MaxTokenLength:            10,
		BytesToGenerate:           6,
		MaxGeneratingAttempts:     1,
		MaxStoringAttempts:        1,
		DeletionQueueBuffer:       4,
		DeletionBatchSize:         1,
		DeletionQueueFlushTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("не удалось создать сервис: %v", err)
	}
	return svc
}

// TestBindTransportListeners проверяет bind-фазу: оба слушателя открываются
// до старта серверов, конфликт любого порта фейлится ошибкой с адресатом,
// а при неудаче второго бинда первый слушатель не остаётся полуоткрытым.
func TestBindTransportListeners(t *testing.T) {
	t.Run("успешный бинд обоих адресов", func(t *testing.T) {
		httpLn, grpcLn, err := bindTransportListeners("127.0.0.1:0", "127.0.0.1:0")
		assert.NoError(t, err)
		assert.NotNil(t, httpLn)
		assert.NotNil(t, grpcLn)
		_ = httpLn.Close()
		_ = grpcLn.Close()
	})

	t.Run("занятый HTTP-порт — ошибка с указанием адреса", func(t *testing.T) {
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer func() { _ = busy.Close() }()

		_, _, err = bindTransportListeners(busy.Addr().String(), "127.0.0.1:0")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "HTTP-адрес")
	})

	t.Run("занятый gRPC-порт — HTTP-слушатель из пары закрывается", func(t *testing.T) {
		grpcBusy, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		defer func() { _ = grpcBusy.Close() }()

		// Стабильный HTTP-адрес: занять эфемерный порт, отпустить, переиспользовать.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		assert.NoError(t, err)
		httpAddr := probe.Addr().String()
		_ = probe.Close()

		_, _, err = bindTransportListeners(httpAddr, grpcBusy.Addr().String())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "gRPC-адрес")

		// При повторном бинде того же HTTP-адреса слушатель, открытый
		// при неудавшейся паре, закрыт.
		httpLn, _, err := bindTransportListeners(httpAddr, "127.0.0.1:0")
		assert.NoError(t, err, "HTTP-слушатель из неудавшейся пары должен быть закрыт")
		if err == nil {
			_ = httpLn.Close()
		}
	})
}

// TestWaitTransportStop проверяет фазу ожидания: сигнал ведёт в штатный путь
// с кодом 0, сбой транспорта — в тот же путь, но с event «shutdown on transport
// failure» и кодом 1; логи в обоих ветках содержат причину.
func TestWaitTransportStop(t *testing.T) {
	t.Run("сигнал ОС — код 0 и лог сигнала", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		// signal.NotifyContext в main отменяет контекст с Cause = context.Canceled:
		// waitTransportStop читает Cause как error и логирует его текст, поэтому
		// в тесте отменяем тем же значением — лог идентичен продакшену.
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.Canceled)

		exitCode := 0
		var errCh chan serverFailure // nil: select разрешится по ctx.Done()
		event := waitTransportStop(ctx, errCh, &exitCode, logger)

		assert.Equal(t, 0, exitCode, "сигнал не должен менять код выхода")
		assert.Equal(t, "shutdown on signal", event.String)

		found := false
		for _, e := range logs.All() {
			if e.Message == "получен сигнал завершения" {
				found = true
				ctxMap := e.ContextMap()
				assert.Equal(t, "context canceled", ctxMap["cause"])
				assert.Equal(t, "shutdown on signal", ctxMap["event"])
			}
		}
		assert.True(t, found, "лог о сигнале не залогирован")
	})

	t.Run("сбой транспорта — код 1 и лог сбоя", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)

		errCh := make(chan serverFailure, 1)
		errCh <- serverFailure{source: "running HTTP server", err: errors.New("смоделированный сбой")}

		exitCode := 0
		// ctx не отменён: в этой ветке context.Cause не вызывается —
		// регрессия прошлой паники (Cause(nil).Error()) не воспроизводится.
		event := waitTransportStop(context.Background(), errCh, &exitCode, logger)

		assert.Equal(t, 1, exitCode, "сбой транспорта должен задавать код выхода 1")
		assert.Equal(t, "shutdown on transport failure", event.String)

		found := false
		for _, e := range logs.All() {
			if e.Message == "транспорт завершился с ошибкой — переход к штатной остановке" {
				found = true
				ctxMap := e.ContextMap()
				assert.Equal(t, zapcore.ErrorLevel, e.Level)
				assert.Equal(t, "смоделированный сбой", ctxMap["cause"])
				assert.Equal(t, "running HTTP server", ctxMap["source"])
				assert.Equal(t, "shutdown on transport failure", ctxMap["event"])
			}
		}
		assert.True(t, found, "лог о сбое транспорта не залогирован")
	})
}

// TestShutdownStageCompletes проверяет единый путь штатной остановки на
// минимальной сборке зависимостей: серверы без слушателей останавливаются
// немедленно, процессор удалений доводится до конца (очередь закрыта),
// приёмник аудита закрыт, финальный лог «сервис остановлен» проставлен.
func TestShutdownStageCompletes(t *testing.T) {
	svc := newTestService(t)
	defer svc.CleanUp()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var backgroundWg sync.WaitGroup
	backgroundWg.Add(1)
	go func() {
		defer backgroundWg.Done()
		svc.StartItemsDeletionProcessor(ctx)
	}()

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	sink := &closerObserver{}
	auditor := audit.NewBroadcaster(logger, sink)

	shutdown := shutdownStage{
		mainLogger:     logger,
		serverLogger:   logger,
		grpcLogger:     logger,
		server:         &http.Server{},
		grpcServer:     grpc.NewServer(),
		svc:            svc,
		backgroundWg:   &backgroundWg,
		auditor:        auditor,
		auditObservers: []audit.Observer{sink},
	}
	shutdown.run(zap.String("event", "test"))

	assert.True(t, sink.isClosed(), "приёмник аудита должен быть закрыт после остановки")
	assert.NotPanics(t, func() {
		svc.StopItemsDeletionProcessor()
	}, "повторное закрытие очереди удалений должно быть безопасным")

	found := false
	for _, e := range logs.All() {
		if e.Message == "сервис остановлен" {
			found = true
		}
	}
	assert.True(t, found, "финальный лог «сервис остановлен» не залогирован")
}

// TestTransportFailureSubprocess — приёмочный тест сценария из замечания
// ревью: смоделированный сбой уже работавшего транспорта приводит к коду
// выхода 1 через штатную остановку (без logger.Fatal и без аварийного выхода).
func TestTransportFailureSubprocess(t *testing.T) {
	if testing.Short() {
		t.Skip("запускает вспомогательный процесс — пропускается в коротком режиме")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestTransportFailureExitCodeHelper$")
	cmd.Env = append(os.Environ(), "GO_TEST_TRANSPORT_FAILURE=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var (
		mu  sync.Mutex
		out []string
	)
	collect := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			mu.Lock()
			out = append(out, sc.Text())
			mu.Unlock()
		}
	}
	var pipesWg sync.WaitGroup
	pipesWg.Add(2)
	go func() { defer pipesWg.Done(); collect(stdout) }()
	go func() { defer pipesWg.Done(); collect(stderr) }()

	waitSubprocessMarker(t, &mu, &out, "TRANSPORT_STARTED")

	pipesDone := make(chan struct{})
	go func() { pipesWg.Wait(); close(pipesDone) }()
	select {
	case <-pipesDone:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("вспомогательный процесс не завершился после сбоя транспорта")
	}

	exitErr, ok := cmd.Wait().(*exec.ExitError)
	assert.True(t, ok, "процесс должен завершиться с ненулевым кодом выхода")
	if ok {
		assert.Equal(t, 1, exitErr.ExitCode(), "сбой транспорта должен давать код выхода 1")
	}

	joined := strings.Join(out, "\n")
	assert.Contains(t, joined, "транспорт завершился с ошибкой — переход к штатной остановке")
	assert.Contains(t, joined, "сервис остановлен")
	assert.Contains(t, joined, "HELPER_SHUTDOWN_COMPLETE",
		"хелпер должен довести штатную остановку до конца без сбоев")
	// Сбой не должен включать аварийный путь: сообщения повторного сигнала
	// и аварийного выхода в логе отсутствуют.
	assert.NotContains(t, joined, "повторный сигнал во время остановки")
}

// TestTransportFailureExitCodeHelper — вспомогательный процесс для
// TestTransportFailureSubprocess: повторяет структуру main (bind-фаза,
// старт обоих серверов, errCh, waitTransportStop, startEmergencyExit,
// shutdownStage.run) на минимальной сборке зависимостей и завершается
// по deferred-хелперу applyExitCode с кодом 1 — так же, как это делает
// main при сбое транспорта.
func TestTransportFailureExitCodeHelper(t *testing.T) {
	if os.Getenv("GO_TEST_TRANSPORT_FAILURE") == "" {
		t.Skip("вспомогательный процесс; запускается из TestTransportFailureSubprocess")
	}
	logger, err := zap.NewDevelopment()
	if err != nil {
		t.Fatal(err)
	}

	// Код выхода применяется последним deferred'ом — как в main.
	exitCode := 0
	defer applyExitCode(&exitCode)

	svc := newTestService(t)
	defer svc.CleanUp()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var backgroundWg sync.WaitGroup
	backgroundWg.Add(1)
	go func() {
		defer backgroundWg.Done()
		svc.StartItemsDeletionProcessor(ctx)
	}()

	sink := &closerObserver{}
	auditor := audit.NewBroadcaster(logger, sink)

	httpListener, grpcListener, err := bindTransportListeners("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server := &http.Server{Handler: http.NewServeMux()}
	grpcServer := grpc.NewServer()

	go func() { _ = server.Serve(httpListener) }()
	go func() { _ = grpcServer.Serve(grpcListener) }()

	fmt.Printf("ADDR=%s\n", httpListener.Addr().String())
	fmt.Println("TRANSPORT_STARTED")

	// Смоделированный сбой уже работавшего транспорта — как если бы его
	// отправила горутина HTTP-сервера. Оба транспорта к этому моменту
	// реально стартовали (серверы работают на готовых слушателях).
	errCh := make(chan serverFailure, 2)
	errCh <- serverFailure{source: "running HTTP server", err: errors.New("смоделированный сбой транспорта")}

	event := waitTransportStop(ctx, errCh, &exitCode, logger)

	startEmergencyExit(logger, event)

	shutdown := shutdownStage{
		mainLogger:     logger,
		serverLogger:   logger,
		grpcLogger:     logger,
		server:         server,
		grpcServer:     grpcServer,
		svc:            svc,
		backgroundWg:   &backgroundWg,
		auditor:        auditor,
		auditObservers: []audit.Observer{sink},
	}
	shutdown.run(event)
	fmt.Println("HELPER_SHUTDOWN_COMPLETE")
	// Возврат из helper запускает deferred'ы: CleanUp, затем applyExitCode(1).
}
