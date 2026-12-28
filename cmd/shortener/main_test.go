package main

import (
	"bufio"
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
)

// TestBuildInfo проверяет форматирование сборочной информации: точный вид
// всех трёх строк и подстановку "N/A" вместо пустых значений — признак
// сборки без заливки через -ldflags.
//
// Глобальные переменные buildVersion/buildDate/buildCommit сохраняются
// перед заменой и восстанавливаются после: тест не зависит ни от порядка
// запуска, ни от значений, потенциально залитых флагами линковщика.
func TestBuildInfo(t *testing.T) {
	tests := []struct {
		name    string
		version string
		date    string
		commit  string
		want    string
	}{
		{
			name:    "все значения отсутствуют — сборка без -ldflags",
			version: "",
			date:    "",
			commit:  "",
			want:    "Build version: N/A\nBuild date: N/A\nBuild commit: N/A",
		},
		{
			name:    "все значения заданы",
			version: "v1.2.3",
			date:    "2026-11-12T10:00:00Z",
			commit:  "a1b2c3d",
			want:    "Build version: v1.2.3\nBuild date: 2026-11-12T10:00:00Z\nBuild commit: a1b2c3d",
		},
		{
			name:    "задана только версия",
			version: "v1.2.3-3-g9f8e7d6.dirty",
			date:    "",
			commit:  "",
			want:    "Build version: v1.2.3-3-g9f8e7d6.dirty\nBuild date: N/A\nBuild commit: N/A",
		},
		{
			name:    "заданы дата и коммит, версия пуста",
			version: "",
			date:    "2026-11-12T10:00:00Z",
			commit:  "a1b2c3d",
			want:    "Build version: N/A\nBuild date: 2026-11-12T10:00:00Z\nBuild commit: a1b2c3d",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldVersion, oldDate, oldCommit := buildVersion, buildDate, buildCommit
			defer func() { buildVersion, buildDate, buildCommit = oldVersion, oldDate, oldCommit }()

			buildVersion, buildDate, buildCommit = tt.version, tt.date, tt.commit

			assert.Equal(t, tt.want, buildInfo())
		})
	}
}

// TestOrNA проверяет замену пустой строки на "N/A": непустые значения
// проходят без изменений, пустые и отсутствующие заменяются.
func TestOrNA(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{
			name:  "пустая строка заменяется",
			value: "",
			want:  "N/A",
		},
		{
			name:  "непустая строка проходит как есть",
			value: "v1.2.3",
			want:  "v1.2.3",
		},
		{
			name:  "строка из пробелов не пустая и не заменяется",
			value: " ",
			want:  " ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, orNA(tt.value))
		})
	}
}

// newHangingServer поднимает на эфемерном порту сервер с единственным
// маршрутом /hang: обработчик оповещает о входе закрытием entered и
// блокируется до закрытия release. Используется тестами, проверяющими,
// что остановка дожидается активных запросов.
func newHangingServer(t *testing.T) (*http.Server, string, chan struct{}, chan struct{}) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("не удалось занять эфемерный порт: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ln.Addr().String(), entered, release
}

// newSlowServer поднимает на эфемерном порту сервер, единственный обработчик
// которого сообщает о входе закрытием entered и завершается через delay.
func newSlowServer(t *testing.T, delay time.Duration) (*http.Server, string, chan struct{}) {
	t.Helper()
	entered := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		time.Sleep(delay)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("не удалось занять эфемерный порт: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ln.Addr().String(), entered
}

// TestRunGracefulShutdownWaitsForInFlightHandlers проверяет ключевое свойство
// нового порядка остановки: функция возвращается только после завершения всех
// уже принятых запросов.
func TestRunGracefulShutdownWaitsForInFlightHandlers(t *testing.T) {
	srv, addr, entered, release := newHangingServer(t)

	respCh := make(chan error, 1)
	go func() {
		// t.Error из горутины после завершения теста недопустим — результат
		// передаётся через канал, проверяется в основной горутине теста.
		resp, err := http.Get("http://" + addr + "/hang")
		if err != nil {
			respCh <- err
			return
		}
		// Тело закрывается там же, где получен ответ: анализатор bodyclose
		// не отслеживает ответ, переданный через канал.
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		respCh <- nil
	}()

	<-entered // запрос принят, обработчик в полёте

	returned := make(chan struct{})
	go func() {
		runGracefulShutdown(srv, zap.NewNop(), time.Hour, zap.String("event", "test"))
		close(returned)
	}()

	// Обработчик ещё заблокирован — возврата из остановки быть не должно.
	select {
	case <-returned:
		t.Fatal("runGracefulShutdown вернулся до завершения активного обработчика")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("runGracefulShutdown не вернулся после завершения запроса")
	}

	select {
	case err := <-respCh:
		if err != nil {
			t.Fatalf("запрос завершился ошибкой, хотя обработчик доведён до конца: %v", err)
		}
	default:
		t.Fatal("ответ не получен, хотя обработчик завершился")
	}
}

// TestRunGracefulShutdownWarnAfterThreshold проверяет предупреждение о
// затянувшемся ожидании: если обработчик работает дольше warnAfter,
// логируется Warn, но остановка не прерывается — запрос доводится до конца.
func TestRunGracefulShutdownWarnAfterThreshold(t *testing.T) {
	srv, addr, entered := newSlowServer(t, 200*time.Millisecond)

	go func() {
		resp, err := http.Get("http://" + addr + "/slow")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered

	core, logs := observer.New(zapcore.InfoLevel)
	runGracefulShutdown(srv, zap.New(core), 50*time.Millisecond, zap.String("event", "test"))

	var gotWarn, gotInfo bool
	for _, e := range logs.All() {
		if e.Level == zapcore.WarnLevel && strings.Contains(e.Message, "ожидание завершения активных запросов затянулось") {
			gotWarn = true
		}
		if e.Level == zapcore.InfoLevel && strings.Contains(e.Message, "HTTP-сервер остановлен корректно") {
			gotInfo = true
		}
	}
	assert.True(t, gotWarn, "предупреждение о затянувшемся ожидании не залогировано")
	assert.True(t, gotInfo, "остановка должна завершиться штатно, предупреждение — не таймаут")
}

// TestRunGracefulShutdownNoWarnIfFast проверяет отсутствие ложного
// предупреждения: если остановка уложилась в порог, Warn не логируется.
func TestRunGracefulShutdownNoWarnIfFast(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("не удалось занять эфемерный порт: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	resp, err := http.Get("http://" + ln.Addr().String() + "/ok")
	if err != nil {
		t.Fatalf("запрос к тестовому серверу не удался: %v", err)
	}
	_ = resp.Body.Close()

	core, logs := observer.New(zapcore.InfoLevel)
	runGracefulShutdown(srv, zap.New(core), 100*time.Millisecond, zap.String("event", "test"))

	for _, e := range logs.All() {
		assert.NotEqual(t, zapcore.WarnLevel, e.Level,
			"быстрая остановка не должна логировать предупреждение: %s", e.Message)
	}
}

// TestRunGracefulShutdownEmergencyExitOnSecondSignal проверяет аварийный выход
// по повторному сигналу во время затянувшейся остановки: код выхода 1
// (logger.Fatal — os.Exit внутри библиотеки, прямой вызов не используется) и
// маркер аварийного выхода в выводе.
//
// Вспомогательный процесс запускается как отдельный бинарник — паттерн
// subprocess-тестов, как в internal/config: собственную смерть невозможно
// симулировать внутри обычного go test.
//
// Состояние «после первого сигнала» эмулируется во вспомогательном процессе
// прямым вызовом startEmergencyExit с последующим runGracefulShutdown, поэтому
// единственный реально отправленный сигнал для него является «повторным».
func TestRunGracefulShutdownEmergencyExitOnSecondSignal(t *testing.T) {
	if testing.Short() {
		t.Skip("запускает вспомогательный процесс — пропускается в коротком режиме")
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunGracefulShutdownEmergencyExitHelper$")
	cmd.Env = append(os.Environ(), "GO_TEST_EMERGENCY_EXIT=1")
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

	addrLine := waitSubprocessMarker(t, &mu, &out, "ADDR=")
	addr := strings.TrimSpace(strings.TrimPrefix(addrLine, "ADDR="))

	// Клиент — в горутине: ответ получить не удастся, соединение оборвёт
	// аварийный выход вспомогательного процесса. Если ответ всё же успеет
	// прийти, тело закрывается — анализатор требует закрытия на всех путях.
	go func() {
		resp, err := http.Get("http://" + addr + "/hang")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	waitSubprocessMarker(t, &mu, &out, "HANDLER_ENTERED")
	// Предупреждение появляется изнутри runGracefulShutdown уже после включения
	// аварийного выхода (startEmergencyExit вызывается раньше) — после него
	// сигнал гарантированно попадёт по адресу.
	waitSubprocessMarker(t, &mu, &out, "ожидание завершения активных запросов затянулось")

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}

	pipesDone := make(chan struct{})
	go func() { pipesWg.Wait(); close(pipesDone) }()
	select {
	case <-pipesDone:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("вспомогательный процесс не завершился после повторного сигнала")
	}

	exitErr, ok := cmd.Wait().(*exec.ExitError)
	assert.True(t, ok, "процесс должен завершиться с ненулевым кодом выхода")
	if ok {
		assert.Equal(t, 1, exitErr.ExitCode(), "аварийный выход logger.Fatal должен давать код 1")
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, strings.Join(out, "\n"), "повторный сигнал во время остановки")
}

// waitSubprocessMarker ждёт появления строки с маркером в собранном выводе
// вспомогательного процесса и возвращает найденную строку.
func waitSubprocessMarker(t *testing.T, mu *sync.Mutex, lines *[]string, marker string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		found := ""
		for _, l := range *lines {
			if strings.Contains(l, marker) {
				found = l
				break
			}
		}
		dump := strings.Join(*lines, "\n")
		mu.Unlock()
		if found != "" {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("маркер %q не появился в выводе вспомогательного процесса:\n%s", marker, dump)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunGracefulShutdownEmergencyExitHelper — вспомогательный процесс для
// TestRunGracefulShutdownEmergencyExitOnSecondSignal: поднимает сервер с
// зависшим обработчиком, включает аварийный выход (startEmergencyExit) и
// входит в runGracefulShutdown с малым порогом предупреждения — так же, как
// это делает main после начала штатной остановки (сигнал ОС или сбой
// транспорта, см. waitTransportStop). Состояние «после первого сигнала»
// достигается этими вызовами, поэтому реальный сигнал от родителя для
// процесса — «повторный».
// Перед вызовом runGracefulShutdown процесс дожидается входа родительского
// запроса в обработчик (по каналу, а не по выводу): запуск остановки до
// подключения клиента означал бы закрытие слушателя до запроса — обработчик
// никогда не был бы принят, аварийный путь не возник бы.
func TestRunGracefulShutdownEmergencyExitHelper(t *testing.T) {
	if os.Getenv("GO_TEST_EMERGENCY_EXIT") == "" {
		t.Skip("вспомогательный процесс; запускается из TestRunGracefulShutdownEmergencyExitOnSecondSignal")
	}

	logger, err := zap.NewDevelopment()
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{}) // не закрывается: процесс завершается аварийно
	entered := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
		fmt.Println("HANDLER_ENTERED")
		close(entered)
		<-release
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	fmt.Printf("ADDR=%s\n", ln.Addr().String())

	// Дожидаемся, пока запрос родителя дойдёт до обработчика: остановка,
	// запущенная до этого, закрыла бы слушатель раньше клиента — запрос не был
	// бы принят и аварийный путь (зависший обработчик в полёте) не возник бы.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("запрос от родительского теста не дошёл до обработчика")
	}

	// Порог предупреждения мал: его появление — точка синхронизации для
	// родителя, означающая, что остановка началась, а аварийный канал уже
	// зарегистрирован (startEmergencyExit вызывается раньше). Само по себе
	// предупреждение запрос в полёте не доказывает — гарантия полёта
	// обеспечена ожиданием entered выше.
	startEmergencyExit(logger, zap.String("event", "helper"))
	runGracefulShutdown(srv, logger, 50*time.Millisecond, zap.String("event", "helper"))
}
