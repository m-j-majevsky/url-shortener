// Package main собирает конфигурацию сервиса, выбирает хранилище,
// прогоняет миграции и запускает HTTP-сервер с логгером, аудитом
// и маршрутизацией; остановка — по сигналам завершения, с дедлайном
// на доставку событий аудита.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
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
	"github.com/m-j-majevsky/url-shortener/internal/handler"
	"github.com/m-j-majevsky/url-shortener/internal/logger"
	"github.com/m-j-majevsky/url-shortener/internal/repository"
	"github.com/m-j-majevsky/url-shortener/internal/service"
	"github.com/m-j-majevsky/url-shortener/migrations"

	"go.uber.org/zap"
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
// работы сервиса. Согласован по порядку величины с ShutdownTimeout: за это время
// воркеры успевают доотправить нормальный объём накопившихся событий, но
// недоступный удалённый приёмник не способен затянуть остановку на минуты.
const auditCloseTimeout = 10 * time.Second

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
	serviceLogger := parentLogger.With(zap.String(component, "service"))
	auditLogger := parentLogger.With(zap.String(component, "audit"))

	if emptySigningKey {
		mainLogger.Warn("переменная окружения SIGNING_KEY не задана, используется значение по умолчанию")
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

	svc, router, err := makeServiceAndRouter(handlerLogger, svcConfig, cfg, auditor)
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

	// TLS-конфигурация собирается только при включённом HTTPS: флаг -s /
	// ENABLE_HTTPS. Ошибка сборки (адрес без порта, сбой генерации ключа)
	// фатальна — без валидного сертификата сервер в TLS-режиме запускать нельзя.
	var tlsConfig *tls.Config
	if cfg.EnableHTTPS {
		var err error
		tlsConfig, err = buildTLSConfig(cfg.ServerRunAddress, mainLogger)
		if err != nil {
			mainLogger.Fatal("не удалось собрать TLS-конфигурацию",
				zap.String("event", "building TLS config"),
				zap.Error(err))
		}
	}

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

	// Сам сервер запускаем фоном; ошибка запуска (например, занятый порт) отправляется
	// в канал, из которого её читает main, — иначе ошибка терялась бы в горутине:
	// сервис оставался бы живым, но не отвечающим на запросы.
	serverLogger.Info("сервис запущен", zap.String("address", server.Addr),
		zap.String("event", "starting server"),
		zap.Bool("https", cfg.EnableHTTPS))
	errCh := make(chan error, 1)
	go func() {
		if server.TLSConfig != nil {
			errCh <- server.ListenAndServeTLS("", "")
		} else {
			errCh <- server.ListenAndServe()
		}
	}()

	// Блокируем main, пока не придёт сигнал или ошибка запуска сервера
	select {
	case <-ctx.Done():
		// Обычный путь: сигнал завершения — переходим к graceful shutdown
	case err := <-errCh:
		// ErrServerClosed сюда дойти не может: Shutdown ещё не вызывался.
		// log.Fatal завершает процесс немедленно, минуя defers; это допустимо:
		// сервер не начал работу, состояние не изменялось, сохранять нечего.
		serverLogger.Fatal(err.Error(), zap.String("event", "starting HTTP server"))
	}

	// Инициируем graceful shutdown
	event := zap.String("event", "shutdown on signal")
	serverLogger.Info("получен сигнал завершения", zap.String("cause", context.Cause(ctx).Error()), event)

	shutdownCtx, shutdownRelease := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownRelease()

	if err := server.Shutdown(shutdownCtx); err != nil {
		serverLogger.Error("превышен таймаут graceful shutdown HTTP-сервера", zap.Error(err), event)
	} else {
		serverLogger.Info("HTTP-сервер остановлен корректно", event)
	}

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

func makeServiceAndRouter(log *zap.Logger, svcConfig service.ShortenerConfig, cfg config.ApplicationConfig, auditor audit.Notifier) (*service.Shortener, http.Handler, error) {
	svc, err := service.NewShortener(svcConfig)
	if err != nil {
		return nil, nil, err
	}

	// Роутер принимает сервис через композитный интерфейс handler.Shortener,
	// включающий все мелкие интерфейсы.
	rt := handler.NewRouter(handler.NewRouterParams(cfg, svc, auditor, log))

	return svc, rt, nil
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
