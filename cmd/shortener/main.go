// Package main собирает конфигурацию сервиса, выбирает хранилище,
// прогоняет миграции и запускает HTTP- и gRPC-серверы (оба над одним
// экземпляром сервиса) с логгером, аудитом и маршрутизацией.
// Остановка — по сигналам завершения: приём новых
// запросов прекращается немедленно, все принятые дожидаются до конца
// без ограничения по времени, затем сохраняется состояние и закрываются
// ресурсы. Повторный сигнал на любом шаге остановки — аварийный выход
// (см. startEmergencyExit); дедлайн остаётся только на доставку
// событий аудита.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof" // pprof-эндпоинты для профилирования (включается PPROF_ADDR)
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/m-j-majevsky/url-shortener/internal/audit"
	"github.com/m-j-majevsky/url-shortener/internal/config"
	grpcapi "github.com/m-j-majevsky/url-shortener/internal/grpc"
	"github.com/m-j-majevsky/url-shortener/internal/handler"
	"github.com/m-j-majevsky/url-shortener/internal/logger"
	"github.com/m-j-majevsky/url-shortener/internal/repository"
	"github.com/m-j-majevsky/url-shortener/internal/service"
	"github.com/m-j-majevsky/url-shortener/migrations"

	"go.uber.org/zap"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// buildVersion, buildDate и buildCommit — сборочная информация бинарника.
// Все три заливаются при сборке флагами линковщика:
//
//	-ldflags "-X main.buildVersion=... -X main.buildDate=... -X main.buildCommit=..."
//
// (см. цель build в Makefile).
var (
	buildVersion string
	buildDate    string
	buildCommit  string
)

// auditCloseTimeout — дедлайн ожидания доставки событий аудита при завершении
// работы сервиса. За это время воркеры успевают доотправить нормальный объём
// накопившихся событий, но недоступный удалённый приёмник не способен затянуть
// остановку на минуты.
const auditCloseTimeout = 10 * time.Second

// shutdownWaitWarn — порог, после которого логируется предупреждение о
// затянувшемся ожидании завершения активных запросов. Не таймаут: остановка
// не прерывается ни по этому порогу, ни позже.
const shutdownWaitWarn = 10 * time.Second

// hardcodedSigningKey — резервный ключ подписания JWT на случай отсутствия
// SIGNING_KEY (см. ErrEmptySigningKey в internal/config). Существует только
// ради автотестов платформы, которые стартуют со значениями по умолчанию.
const hardcodedSigningKey = "jwt-signing-super-secret"

func main() {
	// Сборочная информация печатается в stdout напрямую через fmt.
	fmt.Println(buildInfo())

	cfg, err := config.LoadApplicationConfig()
	if err != nil && !errors.Is(err, config.ErrEmptySigningKey) {
		log.Fatal(err)
	}
	var emptySigningKey bool
	if errors.Is(err, config.ErrEmptySigningKey) {
		// Т.к. автотесты на платформе должны стартовать со значениями по умолчанию,
		// пока также добавлю ветвь с установкой ключа в явном виде
		cfg.SigningKey = []byte(hardcodedSigningKey)
		// Чтобы все логирование шло через package logger, с помощью флага defaultSigningKey
		// откладываем вывод предупреждения до готовности логгера
		emptySigningKey = true
	}

	parentLogger, err := logger.Initialize(cfg.LogLevel)
	if err != nil {
		log.Fatal(err)
	}
	// Sync() в defer: flush буферов при завершении; ошибка
	// (например, на не-tty stdout) не влияет на корректность работы — осознанный игнор.
	defer func() { _ = parentLogger.Sync() }()

	const component = "component"
	mainLogger := parentLogger.With(zap.String(component, "main"))
	serverLogger := parentLogger.With(zap.String(component, "server"))
	handlerLogger := parentLogger.With(zap.String(component, "handler"))
	grpcLogger := parentLogger.With(zap.String(component, "grpc"))
	serviceLogger := parentLogger.With(zap.String(component, "service"))
	auditLogger := parentLogger.With(zap.String(component, "audit"))

	if emptySigningKey {
		mainLogger.Warn("SIGNING_KEY не задан, используется значение по умолчанию")
	}

	// pprof-сервер на отдельном порту — включается только переменной окружения.
	if addr := os.Getenv("PPROF_ADDR"); addr != "" {
		go func() {
			mainLogger.Info("pprof-сервер запущен", zap.String("addr", addr))
			if err := http.ListenAndServe(addr, nil); err != nil {
				mainLogger.Warn("pprof-сервер остановлен", zap.Error(err))
			}
		}()
	}

	// Параметры сервиса собираются в main: конфиг самодостаточен и не знает о сервисе
	svcConfig := service.DefaultShortenerConfig()
	svcConfig.Logger = serviceLogger

	// Проба записываемости dead-letter-файла на старте: недоступный путь должен
	// отказать запуск немедленно, а не быть обнаруженным молча в момент первого
	// сбоя хранилища. Побочный эффект — пустой файл создаётся сразу: оператору
	// видно, куда пишется журнал.
	svcConfig.DeadLetterLogFile = cfg.DeadLetterLogFile
	if err := probeDeadLetterFile(svcConfig.DeadLetterLogFile); err != nil {
		mainLogger.Fatal(err.Error(), zap.String("event", "probing dead-letter file"))
	}
	mainLogger.Info("dead-letter-файл готов к записи", zap.String("path", cfg.DeadLetterLogFile))

	// Настройка аудита (паттерн «Наблюдатель»).
	// Приёмники создаются только если соответствующий параметр конфигурации задан;
	// иначе соответствующий приёмник аудита отключён.
	var auditObservers []audit.Observer

	if cfg.AuditFile != "" {
		fileSink, err := audit.NewFileSink(cfg.AuditFile)
		if err != nil {
			mainLogger.Fatal(err.Error(), zap.String("event", "opening audit file sink"))
		}
		auditObservers = append(auditObservers, fileSink)
		mainLogger.Info("файловый приёмник аудита включён", zap.String("path", cfg.AuditFile))
	}

	if cfg.AuditURL != "" {
		auditObservers = append(auditObservers, audit.NewHTTPSink(cfg.AuditURL))
		mainLogger.Info("удалённый приёмник аудита включён", zap.String("url", cfg.AuditURL))
	}

	// Точка диспетчеризации событий аудита; без наблюдателей Notify является no-op
	auditor := audit.NewBroadcaster(auditLogger, auditObservers...)

	// Создаём контекст с возможностью отмены по сигналу для корректного завершения
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()

	var localStorage *repository.LocalStorage
	var saveStateMode bool

	if cfg.DatabaseDSN != "" {
		pool, err := createPool(ctx, cfg.DatabaseDSN)
		if err != nil {
			mainLogger.Fatal(err.Error(), zap.String("event", "creating database connection pool"))
		}
		defer pool.Close()

		// Запрещаем параллельный запуск второго инстанса.
		// pg_try_advisory_lock — session-level: держится, пока жив коннект.
		// При падении процесса коннект рвётся, PostgreSQL автоматически снимает lock.
		const instanceLockKey = 20260101
		lockConn, err := pool.Acquire(ctx)
		if err != nil {
			mainLogger.Fatal("не удалось получить коннект для instance lock", zap.Error(err))
		}

		var locked bool
		err = lockConn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", instanceLockKey).Scan(&locked)
		if err != nil {
			lockConn.Release()
			mainLogger.Fatal("ошибка запроса instance lock", zap.Error(err))
		}
		if !locked {
			lockConn.Release()
			mainLogger.Fatal("другой инстанс url-shortener уже запущен — запуск отменён")
		}
		mainLogger.Info("instance lock захвачен")
		defer func() {
			// Ошибку unlock логируем, но не считаем фатальной: lock всё равно
			// освободится при закрытии пула (снятие session-level lock при разрыве
			// коннекта — гарантия PostgreSQL).
			if _, uerr := lockConn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", instanceLockKey); uerr != nil {
				mainLogger.Warn("не удалось снять advisory lock — он освободится при закрытии пула", zap.Error(uerr))
			}
			lockConn.Release()
		}()

		// Накатываем миграции (после захвата instance lock,
		// чтобы исключить параллельный запуск миграций из второго инстанса)
		if err := migrations.RunMigrations(ctx, cfg.DatabaseDSN); err != nil {
			mainLogger.Fatal(err.Error(), zap.String("event", "executing migrations"))
		}

		pgStorage := repository.NewPgStorage(pool)
		svcConfig.Storage = pgStorage
		mainLogger.Info("включён режим удалённого хранилища", zap.String("event", "preparing storage"))
	} else {
		// Защита от запуска второго инстанса в режиме файлового хранилища:
		// два экземпляра, пишущих в один файл состояния, затёрли бы данные друг друга.
		// flock — advisory lock уровня ОС: держится, пока жив процесс, при падении
		// процесса ОС снимает lock автоматически (аналог pg_try_advisory_lock).
		// С пустым путём блокировка не нужна: хранилище живёт в памяти,
		// и конфликт портов и так не даст запуститься второму экземпляру на том же адресе.
		if cfg.FileStoragePath != "" {
			lockFile, err := acquireFileLock(cfg.FileStoragePath + ".lock")
			if err != nil {
				mainLogger.Fatal(err.Error(), zap.String("event", "acquiring instance lock"))
			}
			defer releaseFileLock(mainLogger, lockFile)
		}

		localStorage, saveStateMode, err = loadLocalStorage(mainLogger, cfg.FileStoragePath)
		if err != nil {
			mainLogger.Fatal(err.Error(), zap.String("event", "loading storage state from file"))
		}

		svcConfig.Storage = localStorage
		mainLogger.Info("включён режим локального хранилища", zap.String("event", "preparing storage"))
	}

	if saveStateMode && cfg.FileStoragePath != "" {
		// Режим сохранения локального хранилища в файл
		defer saveStateDeferred(mainLogger, localStorage, cfg.FileStoragePath)
	}

	// Доверенная подсеть внутреннего API:
	// при старте фиксируем её состояние в логе.
	if cfg.TrustedSubnetNet != nil {
		mainLogger.Info("доверенная подсеть внутреннего API задана",
			zap.String("trusted_subnet", cfg.TrustedSubnet))
	} else {
		mainLogger.Info("доверенная подсеть не задана — эндпоинт /api/internal/stats закрыт для всех запросов")
	}

	// TLS-конфигурации собираются только при включённом HTTPS: флаг -s /
	// ENABLE_HTTPS. Ошибка сборки (адрес без порта, сбой генерации ключа)
	// фатальна — без валидного сертификата сервер в TLS-режиме запускать нельзя.
	// Сертификаты генерируются отдельно для HTTP и для gRPC: порт в сертификат
	// не входит, но SAN-наборы у двух адресов могут отличаться.
	var tlsConfig, grpcTLSConfig *tls.Config
	if cfg.EnableHTTPS {
		var err error
		tlsConfig, err = buildTLSConfig(cfg.ServerRunAddress, mainLogger)
		if err != nil {
			mainLogger.Fatal("не удалось собрать TLS-конфигурацию",
				zap.String("event", "building TLS config"),
				zap.Error(err))
		}
		grpcTLSConfig, err = buildTLSConfig(cfg.GRPCAddress, mainLogger)
		if err != nil {
			mainLogger.Fatal("не удалось собрать TLS-конфигурацию gRPC-сервера",
				zap.String("event", "building TLS config"),
				zap.Error(err))
		}
	}

	// gRPC-опции: TLS-транспорт при включённом HTTPS. credentials.NewTLS
	// клонирует конфигурацию и гарантирует ALPN "h2" в NextProtos —
	// обязательное условие работы gRPC (поверх HTTP/2).
	var grpcOpts []grpc.ServerOption
	if grpcTLSConfig != nil {
		grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(grpcTLSConfig)))
	}

	svc, router, grpcServer, err := makeServiceAndServers(handlerLogger, grpcLogger, svcConfig, cfg, auditor, grpcOpts...)
	if err != nil {
		mainLogger.Fatal(err.Error(), zap.String("event", "initializing service"))
	}
	defer svc.CleanUp()

	// Настраиваем глобальную систему канализации и обработки запросов на удаление записей (DELETE /api/user/urls)
	var backgroundWg sync.WaitGroup
	backgroundWg.Add(1)
	go func() {
		defer backgroundWg.Done()
		svc.StartItemsDeletionProcessor(ctx)
	}()

	// Создаем сервер явно, поскольку ссылку на него придется использовать для shutdown'а по сигналу от ОС
	server := &http.Server{
		Addr:      cfg.ServerRunAddress,
		Handler:   router,
		TLSConfig: tlsConfig,
	}

	// Ошибки сервера (в т.ч. неудавшиеся TLS-рукопожатия) идут в наш
	// логгер, а не в дефолтный stdlib-лог.
	serverErrorLog, err := zap.NewStdLogAt(mainLogger, zap.ErrorLevel)
	if err != nil {
		mainLogger.Fatal("не удалось создать адаптер лога ошибок сервера", zap.Error(err))
	}
	server.ErrorLog = serverErrorLog

	// Лиснер gRPC создаётся до старта сервера.
	grpcListener, err := net.Listen("tcp", cfg.GRPCAddress)
	if err != nil {
		mainLogger.Fatal(err.Error(), zap.String("event", "creating gRPC listener"))
	}

	// Оба сервера запускаем фоном; ошибка запуска (например, занятый порт)
	// отправляется в общий канал сбоев, из которого её читает main, — иначе
	// ошибка терялась бы в горутине: сервис оставался бы живым, но не
	// отвечающим на запросы.
	serverLogger.Info("сервис запущен", zap.String("address", server.Addr),
		zap.String("event", "starting server"),
		zap.Bool("https", cfg.EnableHTTPS))
	grpcLogger.Info("gRPC-сервер запущен", zap.String("address", grpcListener.Addr().String()),
		zap.String("event", "starting gRPC server"),
		zap.Bool("https", cfg.EnableHTTPS))
	errCh := make(chan serverFailure, 2)
	go func() {
		var err error
		if server.TLSConfig != nil {
			err = server.ListenAndServeTLS("", "")
		} else {
			err = server.ListenAndServe()
		}
		// HTTP-горутина отправляет всегда: ListenAndServe после Shutdown
		// возвращает ErrServerClosed, буфер канала не даёт горутине зависнуть
		// до конца процесса. Select ниже к этому моменту уже разрешён.
		errCh <- serverFailure{source: "starting HTTP server", err: err}
	}()
	go func() {
		// После GracefulStop метод Serve возвращает nil — это не сбой,
		// поэтому отправляем только реальную ошибку.
		if err := grpcServer.Serve(grpcListener); err != nil {
			errCh <- serverFailure{source: "starting gRPC server", err: err}
		}
	}()

	// Блокируем main, пока не придёт сигнал или ошибка запуска одного из серверов
	select {
	case <-ctx.Done():
		// Обычный путь: сигнал завершения — переходим к graceful shutdown
	case sf := <-errCh:
		// ErrServerClosed сюда дойти не может: Shutdown ещё не вызывался.
		// log.Fatal завершает процесс немедленно, минуя defers; это допустимо:
		// сервер не начал работу, состояние не изменялось, сохранять нечего.
		serverLogger.Fatal(sf.err.Error(), zap.String("event", sf.source))
	}

	// Инициируем graceful shutdown: прекращаем приём новых запросов и ждём
	// завершения всех уже принятых без ограничения по времени. Подробности
	// семантики (предупреждение о затянувшемся ожидании) — в док-комментарии
	// runGracefulShutdown.
	event := zap.String("event", "shutdown on signal")
	serverLogger.Info("получен сигнал завершения", zap.String("cause", context.Cause(ctx).Error()), event)

	// Аварийный выход по повторному сигналу. Включается после первого сигнала
	// и действует до конца работы процесса: повторный сигнал прерывает любую
	// фазу остановки — ожидание Shutdown, дрейн очереди удалений, дрейн
	// аудита, а также фазу defer (сохранение состояния, снятие локов, закрытие
	// пула). Регистрация снимается только смертью процесса (см.
	// startEmergencyExit): defer-регистрация невозможна до первого сигнала,
	// а значит любой отложенный signal.Stop снимал бы защиту раньше, чем
	// заканчивается сохранение состояния.
	startEmergencyExit(mainLogger, event)

	// Останавливаем оба сервера параллельно: HTTP и gRPC независимы, ожидание
	// по очереди только удлинило бы остановку. Оба дожидаются завершения всех
	// принятых запросов/RPC без дедлайна (см. комментарии runGracefulShutdown
	// и stopGRPCServer).
	var serversStopped sync.WaitGroup
	serversStopped.Add(2)
	go func() {
		defer serversStopped.Done()
		runGracefulShutdown(server, serverLogger, shutdownWaitWarn, event)
	}()
	go func() {
		defer serversStopped.Done()
		stopGRPCServer(grpcServer, grpcLogger, shutdownWaitWarn, event)
	}()
	serversStopped.Wait()

	// Закрываем канал для мягкой остановки глобального процесса канализации и обработки
	// запросов на удаление записей (DELETE /api/user/urls)
	svc.StopItemsDeletionProcessor()
	mainLogger.Info("входной канал очереди обработчика удалений закрыт", event)

	// Дожидаемся окончания обработки данных в канале, их сохранения или логирования ошибки
	backgroundWg.Wait()

	// Дожидаемся доставки всех отправленных событий аудита с дедлайном, затем
	// закрываем приёмники (файловый приёмник держит открытый файл, его нужно закрыть).
	// Без дедлайна недоступный удалённый приёмник способен затянуть остановку
	// сервиса на очередь накопившихся событий, умноженную на таймаут одной отправки.
	auditDone := make(chan struct{})
	go func() {
		auditor.Close()
		close(auditDone)
	}()

	select {
	case <-auditDone:
		closeAuditSinks(mainLogger, auditObservers)
	case <-time.After(auditCloseTimeout):
		// Дедлайн истёк: приёмники сознательно не закрываем — воркеры аудита ещё
		// могут отправлять события, и закрытие файла посреди записи дало бы ошибки.
		// Оставшаяся горутина завершится вместе с процессом.
		mainLogger.Error("истекло время ожидания доставки аудита, приёмники аудита не закрыты",
			zap.Duration("timeout", auditCloseTimeout), event)
	}

	mainLogger.Info("сервис остановлен", zap.String("event", "shutdown complete"))
}

// serverFailure — сбой одного из транспортных серверов, доставляется в общий
// канал: main атрибутирует источник в логе и завершает процесс.
type serverFailure struct {
	source string
	err    error
}

// runGracefulShutdown инициирует мягкую остановку HTTP-сервера и дожидается
// её завершения (предполагается вызов после получения первого сигнала и
// включения аварийного выхода — см. startEmergencyExit).
//
// server.Shutdown немедленно прекращает приём новых запросов и ждёт завершения
// всех уже принятых. Дедлайн сознательно не ставится: прерывание по таймауту
// не завершает обработчики — после возврата Shutdown они продолжают работать
// и делать записи, а сохранение состояния выполняется позже, и поздняя запись
// могла бы не попасть в снимок. Ожидание длится ровно столько, сколько нужно
// последнему активному запросу.
//
// Если ожидание длится дольше warnAfter, логируется предупреждение. Это не
// таймаут: остановка продолжается до естественного завершения всех запросов.
func runGracefulShutdown(server *http.Server, logger *zap.Logger, warnAfter time.Duration, event zap.Field) {
	// Предупреждение о затянувшемся ожидании: таймер не прерывает остановку.
	// waitDone закрывается сразу после возврата Shutdown, чтобы горутина
	// не оставалась жить до конца процесса.
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-time.After(warnAfter):
			logger.Warn("ожидание завершения активных запросов затянулось, остановка продолжается",
				zap.Duration("warn_after", warnAfter), event)
		case <-waitDone:
		}
	}()

	shutdownErr := server.Shutdown(context.Background())
	close(waitDone)
	if shutdownErr != nil {
		// Оборонительная ветка: с фоновым контекстом Shutdown не возвращает
		// ctx.Err() — здесь возможны только нетипизированные ошибки
		// внутреннего состояния сервера. Обработчики к этому моменту
		// завершились (или ожидать нечего), поэтому завершаемся штатно.
		logger.Error("graceful shutdown HTTP-сервера завершился с ошибкой", zap.Error(shutdownErr), event)
	} else {
		logger.Info("HTTP-сервер остановлен корректно", event)
	}
}

// stopGRPCServer инициирует мягкую остановку gRPC-сервера и дожидается её
// завершения (зеркально runGracefulShutdown; выполняется параллельно с ним).
//
// GracefulStop прекращает приём новых вызовов и ждёт завершения всех уже
// принятых. Дедлайн сознательно не ставится — по тем же причинам, что и у
// HTTP-версии: прерывание по таймауту не завершает обработчики, а поздняя
// запись могла бы не попасть в снимок состояния. Ожидание длится ровно
// столько, сколько нужно последнему активному вызову; при затягивании
// логируется предупреждение — это не таймаут.
//
// После GracefulStop метод Serve возвращает nil — это не сбой, и в общий канал
// сбоев не отправляется (см. горутину запуска gRPC-сервера).
func stopGRPCServer(server *grpc.Server, logger *zap.Logger, warnAfter time.Duration, event zap.Field) {
	// Предупреждение о затянувшемся ожидании: таймер не прерывает остановку.
	// waitDone закрывается сразу после возврата GracefulStop, чтобы горутина
	// не оставалась жить до конца процесса.
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-time.After(warnAfter):
			logger.Warn("ожидание завершения активных RPC-вызовов затянулось, остановка продолжается",
				zap.Duration("warn_after", warnAfter), event)
		case <-waitDone:
		}
	}()

	server.GracefulStop()
	close(waitDone)
	logger.Info("gRPC-сервер остановлен корректно", event)
}

// startEmergencyExit включает аварийный выход по повторному сигналу
// завершения (SIGINT/SIGTERM/SIGQUIT): logger.Fatal завершает процесс
// с кодом 1. Прямой os.Exit не используется — правило exitinmain статического
// анализатора (см. cmd/staticlint); logger.Fatal выполняет os.Exit внутри
// библиотеки, что прямым вызовом не считается. Deferred-вызовы при аварийном
// выходе не исполняются — сознательно: best-effort сохранение перед выходом
// дало бы обратный эффект, SaveToFile берёт мьютекс хранилища, который может
// удерживать зависший обработчик, и подстраховка повисла бы. Состояние
// с момента последнего сохранения теряется:
// в удалённом режиме целостность БД гарантируется транзакциями, а
// session-level advisory lock снимается разрывом коннекта.
//
// Функция предполагается к вызову после получения первого сигнала: сигнал
// доставляется во все зарегистрированные каналы, и заранее подписанный канал
// принял бы первый же сигнал — graceful shutdown не начался бы вовсе.
// Регистрация после получения первого сигнала оставляет каналу только
// последующие доставки. Принимаемая гонка: сигнал, пришедший в микроокно
// между срабатыванием основного канала и регистрацией аварийного, попадает
// в уже сработавший канал NotifyContext и теряется без аварийного выхода;
// окно микроскопическое — считаем это приемлемым.
//
// signal.Stop сознательно не вызывается: защита должна действовать до самого
// конца работы процесса, включая фазу defer (сохранение состояния, снятие
// локов, закрытие пула), а defer-регистрация невозможна до первого сигнала —
// любой отложенный signal.Stop снимал бы защиту раньше, чем закончилось
// сохранение состояния. Горутина живёт до конца процесса; при завершении
// процесса она завершается вместе с ним, поэтому утечки нет.
func startEmergencyExit(log *zap.Logger, event zap.Field) {
	emergency := make(chan os.Signal, 1)
	signal.Notify(emergency, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		// Ожидание повторного сигнала; горутина живёт до конца процесса.
		sig := <-emergency
		_ = log.Sync()
		log.Fatal("повторный сигнал во время остановки — аварийный выход, штатное завершение прервано",
			zap.String("signal", sig.String()), event)
	}()
}

// buildInfo формирует сообщение о сборочной информации для вывода при старте:
// три строки с версией, датой и хешем коммита сборки. Пустое значение любой
// переменной (сборка без -ldflags) отображается как "N/A".
func buildInfo() string {
	return fmt.Sprintf(
		"Build version: %s\nBuild date: %s\nBuild commit: %s",
		orNA(buildVersion), orNA(buildDate), orNA(buildCommit),
	)
}

// orNA заменяет пустую строку на "N/A" — признак отсутствия сборочной
// информации (см. buildInfo).
func orNA(value string) string {
	if value == "" {
		return "N/A"
	}
	return value
}

// probeDeadLetterFile проверяет, что dead-letter-файл доступен для дозаписи:
// открывает его (создавая при отсутствии) и сразу закрывает.
func probeDeadLetterFile(path string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("dead-letter-файл %q недоступен для дозаписи: %w", path, err)
	}
	return f.Close()
}

// Создаёт настроенный пул соединений и проверяет подключение.
//
// Реализация навеяна подходом Bazys'а:
// https://github.com/Bazys/practicum-webinars/blob/master/videos/main.go: func newPool
//
// Отличие в том, что конфиг я передаю через DSN-строку при запуске.
// Профиль нагрузки ешё не выяснен, и в примере ниже значения параметров произвольные
//
//	./srv.o -l debug \
//	  -d "postgres://url_shortener:SECRET@localhost:30432/url_shortener?sslmode=disable&pool_max_conns=10&pool_max_conn_lifetime=30m&pool_min_conns=2&pool_max_conn_idle_time=5m"
func createPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}

	// Пингуем с таймаутом, чтобы сразу падать, если БД недоступна.
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func loadLocalStorage(log *zap.Logger, storagePath string) (*repository.LocalStorage, bool, error) {
	storage := repository.NewLocalStorage()

	event := zap.String("event", "loading state from file")

	err := storage.LoadFromFile(storagePath)
	if err == nil {
		log.Info("локальное хранилище загружено из файла", zap.String("path", storagePath), event)
		return storage, true, nil
	}

	if errors.Is(err, os.ErrNotExist) {
		log.Info("файл локального хранилища не найден, начинаем с пустого хранилища", zap.String("path", storagePath), event)
		return storage, true, nil
	}

	return nil, false, err
}

// Для сохранения состояния локального хранилища в файл по завершении работы сервиса (предполагается defer вызов)
func saveStateDeferred(log *zap.Logger, storage *repository.LocalStorage, path string) {
	event := zap.String("event", "deferred state saving")
	if err := storage.SaveToFile(path); err != nil {
		log.Error("ошибка сохранения локального хранилища в defer", zap.Error(err), zap.String("path", path), event)
	} else {
		log.Info("локальное хранилище сохранено в defer", zap.String("path", path), event)
	}
}

// acquireFileLock берёт эксклюзивный advisory flock на файл-замок рядом с файлом
// состояния локального хранилища. Отдельный файл ".lock" нужен, чтобы не создавать
// сам файл состояния: LoadFromFile отличает «файла нет — стартуем с пустого
// хранилища» от битого содержимого, и создание пустого файла состояния здесь
// сломало бы эту семантику. Файл-замок при этом остаётся на диске пустым — это
// нормально: lock снимается по закрытию файла или при смерти процесса.
func acquireFileLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, fmt.Errorf("не удалось открыть файл для instance lock %q: %w", path, err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return f, nil
	}
	// Мы уже в ветке ошибки Flock; ошибка Close не изменит исход — осознанный игнор.
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errors.New("другой инстанс url-shortener уже запущен — запуск отменён")
	}
	return nil, fmt.Errorf("ошибка запроса instance lock: %w", err)
}

// releaseFileLock снимает instance lock и закрывает lock-файл (предполагается defer вызов).
func releaseFileLock(log *zap.Logger, f *os.File) {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		log.Error("ошибка снятия instance lock", zap.Error(err))
	}
	if err := f.Close(); err != nil {
		log.Error("ошибка закрытия lock-файла", zap.Error(err))
	}
}

// makeServiceAndServers создаёт единственный экземпляр сервиса и оба его
// транспортных фасада: HTTP-роутер и gRPC-сервер. Оба работают над одним
// сервисом — одно хранилище, один аудит, общие правила обработки.
func makeServiceAndServers(handlerLog, grpcLog *zap.Logger, svcConfig service.ShortenerConfig, cfg config.ApplicationConfig, auditor audit.Notifier, grpcOpts ...grpc.ServerOption) (*service.Shortener, http.Handler, *grpc.Server, error) {
	svc, err := service.NewShortener(svcConfig)
	if err != nil {
		return nil, nil, nil, err
	}

	// Роутер принимает сервис через композитный интерфейс handler.Shortener,
	// включающий все мелкие интерфейсы.
	rt := handler.NewRouter(handler.NewRouterParams(cfg, svc, auditor, handlerLog))

	// gRPC-фасад собирается из тех же деталей: хендлер получает сервис через
	// композитный интерфейс grpcapi.Shortener, сервер — через NewServerParams
	// (там же параметры перехватчика аутентификации). Дополнительные опции
	// (TLS) передаёт main через grpcOpts.
	grpcHandler := grpcapi.NewShortenerServer(grpcapi.NewShortenerServerParams(cfg, svc, auditor, grpcLog))
	grpcSrv := grpcapi.NewServer(grpcapi.NewServerParams(cfg, grpcHandler, svc, grpcLog), grpcOpts...)

	return svc, rt, grpcSrv, nil
}

// closeAuditSinks закрывает приёмники аудита, требующие освобождения ресурсов
// (например, файловый приёмник держит открытый файл).
// Вызывается после завершения доставки событий.
func closeAuditSinks(log *zap.Logger, observers []audit.Observer) {
	for _, obs := range observers {
		// Интерфейс Observer не обязан быть Closeable — закрываем только тех,
		// кто поддерживает io.Closer
		if closer, ok := obs.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				log.Error("ошибка закрытия приёмника аудита", zap.Error(err))
			}
		}
	}
}
