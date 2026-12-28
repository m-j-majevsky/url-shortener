package config

// Тесты слоя конфигурации: четырёхслойный приоритет источников (дефолты <
// файл конфигурации < флаги < переменные окружения), определение пути к
// файлу (-c / -config / CONFIG), строгий разбор файла, доверенный
// транспорт (TRUSTED_SUBNET: приоритеты источников, разбор CIDR, fail-closed
// при пустом значении; TRUSTED_PROXIES: разбор списка IP/CIDR; инвариант
// пары — оба параметра задаются только вместе) и поведение справки -h.
//
// readApplicationConfig создаёт собственные flag.FlagSet и принимает
// аргументы параметром, поэтому подменять flag.CommandLine и os.Args
// в тестах не требуется: окружение изолируется через t.Setenv, аргументы
// передаются напрямую.
//
// Единственное поведение, недоступное прямому юнит-тесту, — завершение
// процесса изнутри пакета flag при разборе -h (ExitOnError → os.Exit(0)):
// в обычном тесте это убило бы весь тестовый бинарник. Такие случаи
// проверяются подпроцессными тестами: родительский тест запускает бинарник
// тестов как дочерний процесс (TestHelpViaSubprocess → TestHelpSubprocess).

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// configEnvKeys — все переменные окружения, читаемые слоем конфигурации.
// Пустое значение считается отсутствующей переменной (см. envOr), поэтому
// «нейтрализация» сводится к установке пустой строки: каждый тест видит
// окружение, не зависящее от машины, а t.Setenv восстанавливает исходное
// состояние после теста.
var configEnvKeys = []string{
	"CONFIG",
	"SERVER_ADDRESS",
	"GRPC_ADDRESS",
	"BASE_URL",
	"LOG_LEVEL",
	"FILE_STORAGE_PATH",
	"DATABASE_DSN",
	"COOKIE_USER_ID",
	"ENABLE_HTTPS",
	"AUDIT_FILE",
	"AUDIT_URL",
	"DEAD_LETTER_FILE",
	"SIGNING_KEY",
	"TRUSTED_SUBNET",
	"TRUSTED_PROXIES",
}

// neutralizeEnv очищает все переменные окружения, читаемые слоем конфигурации.
func neutralizeEnv(t *testing.T) {
	t.Helper()
	for _, key := range configEnvKeys {
		t.Setenv(key, "")
	}
}

// writeConfigFile записывает content в файл во временном каталоге и
// возвращает путь. Каталог удаляется после теста вместе с содержимым.
func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// defaultWant — ожидаемая конфигурация при пустых источниках: жёсткие
// дефолты слоя чтения и значения, не параметризуемые извне. Путь
// dead-letter-файла вычисляется так же, как в readApplicationConfig
// (os.TempDir учитывает TMPDIR), поэтому сравнение стабильно.
func defaultWant() ApplicationConfig {
	return ApplicationConfig{
		LogLevel:          "info",
		ServerRunAddress:  ":8080",
		GRPCAddress:       ":32000",
		TargetBaseURL:     "http://localhost:8080",
		CookieUserIDName:  "user_id_jwt",
		EnableHTTPS:       false,
		DeadLetterLogFile: filepath.Join(os.TempDir(), "emergency_dead_letter.log"),
		CookieUserIDTTL:   24 * time.Hour,
		SigningKey:        []byte(""),
	}
}

// wantCfg возвращает ожидаемую конфигурацию с правками поверх дефолтов:
// тестовые кейсы указывают только отличия от defaultWant.
func wantCfg(apply func(*ApplicationConfig)) ApplicationConfig {
	want := defaultWant()
	if apply != nil {
		apply(&want)
	}
	return want
}

// TestEnvOr закрепляет семантику пустой переменной окружения: пустое
// значение считается отсутствующей переменной, иначе «пустая» env молча
// затирала бы явно переданные значения старших источников.
func TestEnvOr(t *testing.T) {
	t.Setenv("CONFIG_TEST_ENV_OR", "")
	assert.Equal(t, "fallback", envOr("CONFIG_TEST_ENV_OR", "fallback"))

	t.Setenv("CONFIG_TEST_ENV_OR", "value")
	assert.Equal(t, "value", envOr("CONFIG_TEST_ENV_OR", "fallback"))

	assert.Equal(t, "fallback", envOr("CONFIG_TEST_ENV_MISSING", "fallback"))
}

// TestDefaultsWithoutSources проверяет прозрачность файлового слоя: без -c,
// без CONFIG и без флагов/env конфигурация собирается из жёстких дефолтов.
// Этот же кейс гарантирует совместимость с платформенными автотестами,
// стартующими без конфигурационного файла.
func TestDefaultsWithoutSources(t *testing.T) {
	neutralizeEnv(t)

	cfg, err := readApplicationConfig(nil)
	require.NoError(t, err)
	assert.Equal(t, defaultWant(), cfg)
}

// TestFileAgainstFlagAndEnv — таблица приоритетов для ключей из постановки:
// файл проигрывает флагам и переменным окружения, но обязан доживать до
// результата там, где старшие источники молчат. Включены кейсы с неполным
// файлом (отсутствующие ключи — из дефолтов) и пустым JSON-объектом.
func TestFileAgainstFlagAndEnv(t *testing.T) {
	const baseFileJSON = `{"server_address": ":9000", "base_url": "http://file.example", "enable_https": true}`

	tests := []struct {
		name     string
		fileJSON string // пусто — использовать baseFileJSON
		args     []string
		env      map[string]string
		want     ApplicationConfig
	}{
		{
			name: "только файл",
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9000"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
			}),
		},
		{
			name: "флаг перекрывает файл",
			args: []string{"-a", ":9090"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9090"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
			}),
		},
		{
			name: "env перекрывает файл",
			env:  map[string]string{"SERVER_ADDRESS": ":9091"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9091"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
			}),
		},
		{
			name: "env перекрывает и файл, и флаг",
			args: []string{"-a", ":9090", "-b", "http://flag.example"},
			env:  map[string]string{"SERVER_ADDRESS": ":9091", "BASE_URL": "http://env.example"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9091"
				w.TargetBaseURL = "http://env.example"
				w.EnableHTTPS = true
			}),
		},
		{
			name:     "grpc_address из файла",
			fileJSON: `{"server_address": ":9000", "base_url": "http://file.example", "enable_https": true, "grpc_address": ":9300"}`,
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9000"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
				w.GRPCAddress = ":9300"
			}),
		},
		{
			name:     "флаг -g перекрывает файл",
			fileJSON: `{"server_address": ":9000", "base_url": "http://file.example", "enable_https": true, "grpc_address": ":9300"}`,
			args:     []string{"-g", ":9400"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9000"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
				w.GRPCAddress = ":9400"
			}),
		},
		{
			name:     "env GRPC_ADDRESS перекрывает файл и флаг",
			fileJSON: `{"server_address": ":9000", "base_url": "http://file.example", "enable_https": true, "grpc_address": ":9300"}`,
			args:     []string{"-g", ":9400"},
			env:      map[string]string{"GRPC_ADDRESS": ":9500"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9000"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
				w.GRPCAddress = ":9500"
			}),
		},
		{
			name:     "signing_key из файла",
			fileJSON: `{"signing_key": "file-signing-key"}`,
			want: wantCfg(func(w *ApplicationConfig) {
				w.SigningKey = []byte("file-signing-key")
			}),
		},
		{
			name:     "env SIGNING_KEY перекрывает файл",
			fileJSON: `{"signing_key": "file-signing-key"}`,
			env:      map[string]string{"SIGNING_KEY": "env-signing-key"},
			want: wantCfg(func(w *ApplicationConfig) {
				w.SigningKey = []byte("env-signing-key")
			}),
		},
		{
			name: "пустая env равна отсутствующей переменной",
			args: []string{"-a", ":9090"},
			env:  map[string]string{"SERVER_ADDRESS": ""},
			want: wantCfg(func(w *ApplicationConfig) {
				w.ServerRunAddress = ":9090"
				w.TargetBaseURL = "http://file.example"
				w.EnableHTTPS = true
			}),
		},
		{
			name:     "неполный файл: отсутствующие ключи — из дефолтов",
			fileJSON: `{"log_level": "debug"}`,
			want: wantCfg(func(w *ApplicationConfig) {
				w.LogLevel = "debug"
			}),
		},
		{
			name:     "пустой JSON-объект — все дефолты",
			fileJSON: "{}",
			want:     wantCfg(nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}

			content := tt.fileJSON
			if content == "" {
				content = baseFileJSON
			}
			path := writeConfigFile(t, content)

			args := append([]string{"-c", path}, tt.args...)

			cfg, err := readApplicationConfig(args)
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg)
		})
	}
}

// TestExtendedKeysFullStack проверяет ключи за пределами постановки
// (log_level, cookie_user_id, signing_key, audit_file, audit_url,
// dead_letter_file) на всех трёх старших источниках сразу: env сильнее флага, флаг сильнее
// файла, а значение файла доживает, когда задал его только он.
func TestExtendedKeysFullStack(t *testing.T) {
	neutralizeEnv(t)

	path := writeConfigFile(t, `{
		"log_level": "debug",
		"cookie_user_id": "file_cookie",
		"signing_key": "file-signing-key",
		"audit_file": "/tmp/file-audit.log",
		"audit_url": "http://file-audit.example",
		"dead_letter_file": "/tmp/file-dead-letter.log"
	}`)

	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("SIGNING_KEY", "env-signing-key")
	t.Setenv("AUDIT_URL", "http://env-audit.example")
	t.Setenv("DEAD_LETTER_FILE", "/tmp/env-dead-letter.log")

	args := []string{
		"-c", path,
		"-l", "trace",
		"-u", "flag_cookie",
	}

	cfg, err := readApplicationConfig(args)
	require.NoError(t, err)

	want := wantCfg(func(w *ApplicationConfig) {
		w.LogLevel = "error"                // env сильнее флага
		w.CookieUserIDName = "flag_cookie"  // флаг сильнее файла
		w.AuditFile = "/tmp/file-audit.log" // значение задал только файл
		w.AuditURL = "http://env-audit.example"
		w.SigningKey = []byte("env-signing-key") // env сильнее файла, флага нет
		w.DeadLetterLogFile = "/tmp/env-dead-letter.log"
	})
	assert.Equal(t, want, cfg)
}

// TestEnableHTTPSFromFile закрепляет различение «ключ отсутствует» и
// «ключ равен false» через поля-указатели: явный false в файле обязан
// сохраниться как false, а не потеряться среди отсутствующих значений.
// Кейс с env закрепляет перекрытие файла строгой семантикой ParseBool.
func TestEnableHTTPSFromFile(t *testing.T) {
	tests := []struct {
		name     string
		fileJSON string
		env      map[string]string
		want     bool
	}{
		{"ключ отсутствует — дефолт", "{}", nil, false},
		{"явный false сохраняется как false", `{"enable_https": false}`, nil, false},
		{"явный true", `{"enable_https": true}`, nil, true},
		{"env перекрывает файл", `{"enable_https": true}`, map[string]string{"ENABLE_HTTPS": "0"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			path := writeConfigFile(t, tt.fileJSON)

			cfg, err := readApplicationConfig([]string{"-c", path})
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.EnableHTTPS)
		})
	}
}

// TestConfigPathSourcePriority закрепляет правило пути к файлу: непустая
// переменная окружения CONFIG перекрывает флаг -c / -config — единообразно
// с тем, как env перекрывает флаги у остальных опций.
func TestConfigPathSourcePriority(t *testing.T) {
	neutralizeEnv(t)

	envFile := writeConfigFile(t, `{"server_address": ":9001"}`)
	flagFile := writeConfigFile(t, `{"server_address": ":9002"}`)
	t.Setenv("CONFIG", envFile)

	cfg, err := readApplicationConfig([]string{"-c", flagFile})
	require.NoError(t, err)
	assert.Equal(t, ":9001", cfg.ServerRunAddress)
}

// TestConfigPathFlagForms проверяет все формы записи флага пути: раздельную
// и через знак равенства, короткую и длинную.
func TestConfigPathFlagForms(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"-c путь", []string{"-c", "<PATH>"}},
		{"-c=путь", []string{"-c=<PATH>"}},
		{"-config путь", []string{"-config", "<PATH>"}},
		{"--config=путь", []string{"--config=<PATH>"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)
			path := writeConfigFile(t, `{"server_address": ":9003"}`)

			args := make([]string, len(tt.args))
			for i, arg := range tt.args {
				args[i] = strings.ReplaceAll(arg, "<PATH>", path)
			}

			cfg, err := readApplicationConfig(args)
			require.NoError(t, err)
			assert.Equal(t, ":9003", cfg.ServerRunAddress)
		})
	}
}

// TestFileErrors — строгий разбор: любая ошибка чтения или разбора файла,
// путь к которому задан явно, прерывает запуск (fail fast). Сообщение
// обязано содержать путь — оператор должен понять, о каком файле речь.
func TestFileErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) string // возвращает путь к конфигурации
		wantSub string                    // подстрока ожидаемого сообщения
	}{
		{
			name: "несуществующий файл",
			setup: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "absent.json")
			},
			wantSub: "конфигурационный файл",
		},
		{
			name:    "невалидный JSON",
			setup:   func(t *testing.T) string { return writeConfigFile(t, "{") },
			wantSub: "конфигурационный файл",
		},
		{
			name:    "неизвестное поле",
			setup:   func(t *testing.T) string { return writeConfigFile(t, `{"server_adress": ":9000"}`) },
			wantSub: "unknown field",
		},
		{
			name:    "неверный тип значения",
			setup:   func(t *testing.T) string { return writeConfigFile(t, `{"enable_https": "true"}`) },
			wantSub: "cannot unmarshal",
		},
		{
			name:    "пустой файл",
			setup:   func(t *testing.T) string { return writeConfigFile(t, "") },
			wantSub: "файл пуст",
		},
		{
			name:    "данные после JSON-объекта",
			setup:   func(t *testing.T) string { return writeConfigFile(t, "{} {}") },
			wantSub: "лишние данные",
		},
		{
			name:    "путь указывает на каталог",
			setup:   func(t *testing.T) string { return t.TempDir() },
			wantSub: "конфигурационный файл",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)
			path := tt.setup(t)

			cfg, err := readApplicationConfig([]string{"-c", path})
			require.Error(t, err)
			assert.Equal(t, ApplicationConfig{}, cfg)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), tt.wantSub)
		})
	}
}

// TestEnableHTTPSEnvInvalid — строгая семантика переменной ENABLE_HTTPS:
// значение вне списка ParseBool прерывает запуск уже на слое чтения.
func TestEnableHTTPSEnvInvalid(t *testing.T) {
	neutralizeEnv(t)
	t.Setenv("ENABLE_HTTPS", "yes")

	_, err := readApplicationConfig(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "некорректное значение ENABLE_HTTPS")
}

// TestTrustedSubnetSources — таблица приоритетов для доверенной подсети:
// файл проигрывает флагу, флаг — переменной окружения. Пустое значение —
// легальный исход «подсеть не задана»: TrustedSubnetNet остаётся nil,
// доступ к /api/internal/stats закрыт для всех. Для непустых значений
// проверяется разобранная подсеть, включая IPv6.
func TestTrustedSubnetSources(t *testing.T) {
	tests := []struct {
		name     string
		fileJSON string
		args     []string
		env      map[string]string
		want     string // ожидаемая строка TrustedSubnet; пусто — подсеть не задана
	}{
		{
			name: "не задан — дефолт",
		},
		{
			name:     "файл",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			want:     "10.0.0.0/8"},
		{
			name:     "флаг перекрывает файл",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			args:     []string{"-t", "192.168.0.0/16"},
			want:     "192.168.0.0/16",
		},
		{
			name:     "env перекрывает файл и флаг",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			args:     []string{"-t", "192.168.0.0/16"},
			env:      map[string]string{"TRUSTED_SUBNET": "2001:db8::/32"},
			want:     "2001:db8::/32",
		},
		{
			name:     "пустая env не затирает значение файла",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			env:      map[string]string{"TRUSTED_SUBNET": ""},
			want:     "10.0.0.0/8",
		},
		{
			name:     "явно пустое значение в файле — подсеть не задана",
			fileJSON: `{"trusted_subnet": ""}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)

			var args []string
			if tt.fileJSON != "" {
				path := writeConfigFile(t, tt.fileJSON)
				args = append(args, "-c", path)
			}
			args = append(args, tt.args...)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cfg, err := readApplicationConfig(args)
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.TrustedSubnet)
			if tt.want == "" {
				assert.Nil(t, cfg.TrustedSubnetNet)
				return
			}
			require.NotNil(t, cfg.TrustedSubnetNet)
			_, wantNet, err := net.ParseCIDR(tt.want)
			require.NoError(t, err)
			assert.Equal(t, wantNet.String(), cfg.TrustedSubnetNet.String())
		})
	}
}

// TestTrustedProxiesSources — приоритеты источников и разбор списка
// доверенных прокси (TRUSTED_PROXIES): одиночный IP разбирается в сеть /32
// (нормализация To4/To16), пустые элементы списка пропускаются, строка из
// одних разделителей означает «список не задан» (TrustedProxiesNets nil,
// исходная строка сохраняется как есть).
func TestTrustedProxiesSources(t *testing.T) {
	tests := []struct {
		name     string
		fileJSON string
		args     []string
		env      map[string]string
		want     string   // ожидаемая строка TrustedProxies
		wantNets []string // ожидаемый разбор: строки вида "a.b.c.d/32"; пусто — списка нет
	}{
		{
			name: "не задан — дефолт",
		},
		{
			name:     "файл",
			fileJSON: `{"trusted_proxies": "10.0.0.1,192.168.0.0/16"}`,
			want:     "10.0.0.1,192.168.0.0/16",
			wantNets: []string{"10.0.0.1/32", "192.168.0.0/16"},
		},
		{
			name:     "флаг перекрывает файл",
			fileJSON: `{"trusted_proxies": "10.0.0.1,192.168.0.0/16"}`,
			args:     []string{"-p", "10.0.0.2"},
			want:     "10.0.0.2",
			wantNets: []string{"10.0.0.2/32"},
		},
		{
			name:     "env перекрывает файл и флаг",
			fileJSON: `{"trusted_proxies": "10.0.0.1,192.168.0.0/16"}`,
			args:     []string{"-p", "10.0.0.2"},
			env:      map[string]string{"TRUSTED_PROXIES": "2001:db8::1"},
			want:     "2001:db8::1",
			wantNets: []string{"2001:db8::1/128"},
		},
		{
			name:     "пустая env не затирает значение файла",
			fileJSON: `{"trusted_proxies": "10.0.0.1,192.168.0.0/16"}`,
			env:      map[string]string{"TRUSTED_PROXIES": ""},
			want:     "10.0.0.1,192.168.0.0/16",
			wantNets: []string{"10.0.0.1/32", "192.168.0.0/16"},
		},
		{
			name:     "явно пустое значение в файле — список не задан",
			fileJSON: `{"trusted_proxies": ""}`,
		},
		{
			name:     "строка из одних запятых — список не задан",
			fileJSON: `{"trusted_proxies": ",,,"}`,
			want:     ",,,",
		},
		{
			name:     "пробелы вокруг элементов обрезаются",
			fileJSON: `{"trusted_proxies": " 10.0.0.1 , 192.168.0.0/16 "}`,
			want:     " 10.0.0.1 , 192.168.0.0/16 ",
			wantNets: []string{"10.0.0.1/32", "192.168.0.0/16"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			neutralizeEnv(t)

			var args []string
			if tt.fileJSON != "" {
				path := writeConfigFile(t, tt.fileJSON)
				args = append(args, "-c", path)
			}
			args = append(args, tt.args...)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			cfg, err := readApplicationConfig(args)
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.TrustedProxies)
			if len(tt.wantNets) == 0 {
				assert.Nil(t, cfg.TrustedProxiesNets)
				return
			}
			require.Len(t, cfg.TrustedProxiesNets, len(tt.wantNets))
			for i, want := range tt.wantNets {
				assert.Equal(t, want, cfg.TrustedProxiesNets[i].String())
			}
		})
	}
}

// TestTrustedSubnetInvalid — невалидный CIDR даёт ошибку запуска со слоя
// чтения независимо от источника значения (env, флаг, файл): разбор строки
// единый, слой валидации конфигурации не менялся.
func TestTrustedSubnetInvalid(t *testing.T) {
	t.Run("env", func(t *testing.T) {
		neutralizeEnv(t)
		t.Setenv("TRUSTED_SUBNET", "192.168.1.0/33")

		_, err := readApplicationConfig(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенной подсети")
	})

	t.Run("флаг", func(t *testing.T) {
		neutralizeEnv(t)

		_, err := readApplicationConfig([]string{"-t", "not-a-cidr"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенной подсети")
	})

	t.Run("файл", func(t *testing.T) {
		neutralizeEnv(t)
		path := writeConfigFile(t, `{"trusted_subnet": "192.168.1.0/33"}`)

		_, err := readApplicationConfig([]string{"-c", path})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенной подсети")
	})
}

// TestTrustedProxiesInvalid — невалидный элемент списка даёт ошибку запуска
// со слоя чтения независимо от источника значения (env, флаг, файл): разбор
// строки единый, слой валидации конфигурации не менялся.
func TestTrustedProxiesInvalid(t *testing.T) {
	t.Run("env", func(t *testing.T) {
		neutralizeEnv(t)
		t.Setenv("TRUSTED_PROXIES", "10.0.0.1,192.168.1.0/33")

		_, err := readApplicationConfig(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенного прокси")
	})

	t.Run("флаг", func(t *testing.T) {
		neutralizeEnv(t)

		_, err := readApplicationConfig([]string{"-p", "not-a-cidr"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенного прокси")
	})

	t.Run("файл", func(t *testing.T) {
		neutralizeEnv(t)
		path := writeConfigFile(t, `{"trusted_proxies": "192.168.1.0/33"}`)

		_, err := readApplicationConfig([]string{"-c", path})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "некорректное значение доверенного прокси")
	})
}

// TestTrustedPairInvariantFullStack — инвариант пары доверенного транспорта
// через полную точку входа LoadApplicationConfig: задан ровно один из двух
// параметров — ошибка запуска независимо от источника (env, флаг, файл);
// оба заданы — конфигурация проходит с разобранными сетями обоих параметров.
// Без минимально валидных обязательных параметров валидация остановилась бы
// раньше, не дойдя до инварианта.
func TestTrustedPairInvariantFullStack(t *testing.T) {
	load := func(t *testing.T, fileJSON string, args []string, env map[string]string) (ApplicationConfig, error) {
		t.Helper()
		neutralizeEnv(t)
		for k, v := range env {
			t.Setenv(k, v)
		}
		if fileJSON != "" {
			args = append([]string{"-c", writeConfigFile(t, fileJSON)}, args...)
		}
		oldArgs := os.Args
		defer func() { os.Args = oldArgs }()
		os.Args = append([]string{"shortener"}, args...)
		return LoadApplicationConfig()
	}

	baseEnv := map[string]string{
		"SERVER_ADDRESS": ":9000",
		"GRPC_ADDRESS":   ":9300",
		"BASE_URL":       "http://localhost:9000",
		"LOG_LEVEL":      "info",
		"SIGNING_KEY":    "test-signing-key",
	}

	tests := []struct {
		name     string
		fileJSON string
		args     []string
		subnet   string // env TRUSTED_SUBNET; пусто — не задана
		proxy    string // env TRUSTED_PROXIES; пусто — не задан
		wantSub  string // подстрока ожидаемой ошибки; пусто — ошибки нет
	}{
		{
			name:    "env: только подсеть",
			subnet:  "10.0.0.0/8",
			wantSub: "задана доверенная подсеть",
		},
		{
			name:    "env: только прокси",
			proxy:   "127.0.0.1",
			wantSub: "задан список доверенных прокси",
		},
		{
			name:    "флаг: только подсеть",
			args:    []string{"-t", "10.0.0.0/8"},
			wantSub: "задана доверенная подсеть",
		},
		{
			name:    "флаг: только прокси",
			args:    []string{"-p", "127.0.0.1"},
			wantSub: "задан список доверенных прокси",
		},
		{
			name:     "файл: только подсеть",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			wantSub:  "задана доверенная подсеть",
		},
		{
			name:     "файл: только прокси",
			fileJSON: `{"trusted_proxies": "127.0.0.1"}`,
			wantSub:  "задан список доверенных прокси",
		},
		{
			name:     "оба параметра: env + файл — проходит",
			fileJSON: `{"trusted_subnet": "10.0.0.0/8"}`,
			proxy:    "127.0.0.1",
		},
		{
			name:   "оба параметра: env — проходит",
			subnet: "10.0.0.0/8",
			proxy:  "127.0.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := make(map[string]string, len(baseEnv)+2)
			for k, v := range baseEnv {
				env[k] = v
			}
			if tt.subnet != "" {
				env["TRUSTED_SUBNET"] = tt.subnet
			}
			if tt.proxy != "" {
				env["TRUSTED_PROXIES"] = tt.proxy
			}

			cfg, err := load(t, tt.fileJSON, tt.args, env)
			if tt.wantSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantSub)
				return
			}
			require.NoError(t, err)
			_, wantSubnet, err := net.ParseCIDR("10.0.0.0/8")
			require.NoError(t, err)
			_, wantProxy, err := net.ParseCIDR("127.0.0.1/32")
			require.NoError(t, err)
			assert.Equal(t, "10.0.0.0/8", cfg.TrustedSubnet)
			assert.Equal(t, wantSubnet.String(), cfg.TrustedSubnetNet.String())
			assert.Equal(t, "127.0.0.1", cfg.TrustedProxies)
			require.Len(t, cfg.TrustedProxiesNets, 1)
			assert.Equal(t, wantProxy.String(), cfg.TrustedProxiesNets[0].String())
		})
	}
}

// TestHelpAsFlagValue закрепляет семантику детекции справки: -h,
// поглощённый value-флагом (-c / -config), справкой не считается, и файл
// конфигурации читается на общих основаниях — битый путь или невалидный
// JSON приводят к ошибке запуска (fail-fast), а не к молчаливому пропуску.
func TestHelpAsFlagValue(t *testing.T) {
	t.Run("битый файл из CONFIG не пропускается", func(t *testing.T) {
		neutralizeEnv(t)
		path := writeConfigFile(t, "{") // невалидный JSON
		t.Setenv("CONFIG", path)

		cfg, err := readApplicationConfig([]string{"-c", "-h"})
		require.Error(t, err)
		assert.Equal(t, ApplicationConfig{}, cfg)
		assert.Contains(t, err.Error(), path)
		assert.Contains(t, err.Error(), "конфигурационный файл")
	})

	t.Run("без CONFIG значением -c становится сам токен -h", func(t *testing.T) {
		neutralizeEnv(t)

		_, err := readApplicationConfig([]string{"-c", "-h"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"-h"`)
		assert.Contains(t, err.Error(), "конфигурационный файл")
	})

	t.Run("валидный файл из CONFIG читается без справки", func(t *testing.T) {
		neutralizeEnv(t)
		path := writeConfigFile(t, `{"signing_key": "file-signing-key"}`)
		t.Setenv("CONFIG", path)

		cfg, err := readApplicationConfig([]string{"-c", "-h"})
		require.NoError(t, err)
		assert.Equal(t, []byte("file-signing-key"), cfg.SigningKey)
	})
}

// validCfg — минимальная конфигурация, проходящая валидацию; кейсы
// с ошибками меняют ровно одно поле.
func validCfg() ApplicationConfig {
	cfg := defaultWant()
	cfg.SigningKey = []byte("test-signing-key")
	return cfg
}

// TestValidateApplicationConfig — слой валидации: обязательные параметры,
// sentinel-ошибка SIGNING_KEY, инвариант пары доверенного транспорта и
// передача валидной конфигурации без изменений.
func TestValidateApplicationConfig(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ApplicationConfig)
		wantErr error  // ожидаемый sentinel; nil — см. wantSub
		wantSub string // подстрока ожидаемого сообщения ошибки
	}{
		{
			name:    "пустой адрес сервера",
			mutate:  func(c *ApplicationConfig) { c.ServerRunAddress = "" },
			wantSub: "server_address",
		},
		{
			name:    "пустой gRPC-адрес",
			mutate:  func(c *ApplicationConfig) { c.GRPCAddress = "" },
			wantSub: "grpc_address",
		},
		{
			name:    "пустой базовый URL",
			mutate:  func(c *ApplicationConfig) { c.TargetBaseURL = "" },
			wantSub: "base_url",
		},
		{
			name:    "пустой уровень логов",
			mutate:  func(c *ApplicationConfig) { c.LogLevel = "" },
			wantSub: "log_level",
		},
		{
			name:    "пустой ключ подписи — sentinel-ошибка",
			mutate:  func(c *ApplicationConfig) { c.SigningKey = nil },
			wantErr: ErrEmptySigningKey,
		},
		{
			name: "полная конфигурация без доверенного транспорта — проходит",
		},
		{
			name: "задана подсеть без прокси — инвариант пары",
			mutate: func(c *ApplicationConfig) {
				_, subnet, _ := net.ParseCIDR("10.0.0.0/8") // константа — ошибки нет
				c.TrustedSubnet = "10.0.0.0/8"
				c.TrustedSubnetNet = subnet
			},
			wantSub: "задана доверенная подсеть",
		},
		{
			name: "заданы прокси без подсети — инвариант пары",
			mutate: func(c *ApplicationConfig) {
				_, proxy, _ := net.ParseCIDR("127.0.0.1/32")
				c.TrustedProxies = "127.0.0.1"
				c.TrustedProxiesNets = []*net.IPNet{proxy}
			},
			wantSub: "задан список доверенных прокси",
		},
		{
			name: "пара задана вместе — проходит без изменений",
			mutate: func(c *ApplicationConfig) {
				_, subnet, _ := net.ParseCIDR("10.0.0.0/8")
				_, proxy, _ := net.ParseCIDR("127.0.0.1/32")
				c.TrustedSubnet = "10.0.0.0/8"
				c.TrustedSubnetNet = subnet
				c.TrustedProxies = "127.0.0.1"
				c.TrustedProxiesNets = []*net.IPNet{proxy}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validCfg()
			if tt.mutate != nil {
				tt.mutate(&cfg)
			}

			got, err := validateApplicationConfig(cfg)
			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.wantSub != "":
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantSub)
			default:
				require.NoError(t, err)
				assert.Equal(t, cfg, got)
			}
		})
	}
}

// TestLoadApplicationConfig — сквозная проверка точки входа. os.Args
// подменяется на время теста и восстанавливается: LoadApplicationConfig
// читает аргументы процесса, а подпроцессный запуск для этого не нужен.
func TestLoadApplicationConfig(t *testing.T) {
	t.Run("файл, флаги и env вместе", func(t *testing.T) {
		neutralizeEnv(t)
		t.Setenv("SIGNING_KEY", "test-signing-key")
		t.Setenv("LOG_LEVEL", "warn")
		t.Setenv("TRUSTED_SUBNET", "10.0.0.0/8")
		t.Setenv("TRUSTED_PROXIES", "127.0.0.1")
		path := writeConfigFile(t, `{"server_address": ":9100", "base_url": "http://file.example"}`)

		oldArgs := os.Args
		defer func() { os.Args = oldArgs }()
		os.Args = []string{"shortener", "-c", path}

		cfg, err := LoadApplicationConfig()
		require.NoError(t, err)

		// Разобранные параметры доверенного транспорта входят в ожидание как
		// значения: слой чтения обязан не только сохранить строки, но и
		// заполнить TrustedSubnetNet и TrustedProxiesNets.
		_, wantNet, err := net.ParseCIDR("10.0.0.0/8")
		require.NoError(t, err)
		_, wantProxy, err := net.ParseCIDR("127.0.0.1/32")
		require.NoError(t, err)

		want := wantCfg(func(w *ApplicationConfig) {
			w.LogLevel = "warn"          // env сильнее файла
			w.ServerRunAddress = ":9100" // из файла
			w.TargetBaseURL = "http://file.example"
			w.SigningKey = []byte("test-signing-key")
			w.TrustedSubnet = "10.0.0.0/8"
			w.TrustedSubnetNet = wantNet
			w.TrustedProxies = "127.0.0.1"
			w.TrustedProxiesNets = []*net.IPNet{wantProxy}
		})
		assert.Equal(t, want, cfg)
	})

	t.Run("signing_key из файла — без env", func(t *testing.T) {
		neutralizeEnv(t)

		path := writeConfigFile(t, `{"signing_key": "file-signing-key"}`)

		oldArgs := os.Args
		defer func() { os.Args = oldArgs }()
		os.Args = []string{"shortener", "-c", path}

		cfg, err := LoadApplicationConfig()
		require.NoError(t, err)

		want := wantCfg(func(w *ApplicationConfig) {
			w.SigningKey = []byte("file-signing-key")
		})
		assert.Equal(t, want, cfg)
	})

	t.Run("без SIGNING_KEY — ErrEmptySigningKey", func(t *testing.T) {
		neutralizeEnv(t)

		oldArgs := os.Args
		defer func() { os.Args = oldArgs }()
		os.Args = []string{"shortener"}

		_, err := LoadApplicationConfig()
		require.ErrorIs(t, err, ErrEmptySigningKey)
	})
}

// helpScenarioEnv — переменная окружения, переключающая TestHelpSubprocess
// в подпроцессный режим. Имя снабжено префиксом пакета, чтобы не пересекаться
// с переменными приложения и среды CI.
const helpScenarioEnv = "CONFIG_TEST_HELP_SCENARIO"

// TestHelpSubprocess — вспомогательная точка входа подпроцессных тестов
// справки. Родительский тест (TestHelpViaSubprocess) запускает бинарник
// тестов с -test.run=^TestHelpSubprocess$ и сценарием в окружении.
//
// Выделенный процесс нужен потому, что разбор -h в основном проходе
// завершает процесс изнутри пакета flag (ExitOnError → os.Exit(0));
// подпроцесс при этом обязан завершиться с кодом 0 — это и есть проверка.
func TestHelpSubprocess(t *testing.T) {
	scenario := os.Getenv(helpScenarioEnv)
	if scenario == "" {
		return // обычный запуск go test, а не подпроцессный вызов
	}

	neutralizeEnv(t)

	var args []string
	switch scenario {
	case "help_bad_path":
		// CONFIG указывает на несуществующий файл.
		t.Setenv("CONFIG", filepath.Join(t.TempDir(), "absent.json"))
		args = []string{"-h"}
	case "help_bad_json":
		// CONFIG указывает на файл с невалидным JSON.
		t.Setenv("CONFIG", writeConfigFile(t, "{"))
		args = []string{"-h"}
	case "help_empty_file":
		// CONFIG указывает на пустой файл.
		t.Setenv("CONFIG", writeConfigFile(t, ""))
		args = []string{"-h"}
	default:
		t.Fatalf("неизвестный сценарий: %q", scenario)
	}

	if _, err := readApplicationConfig(args); err != nil {
		// Подпроцесс доходит сюда только при регрессии детекции справки:
		// исправная логика распознаёт -h в pre-scan, а основной проход
		// завершает процесс изнутри пакета flag раньше, чем управление
		// вернётся. Родительский тест фиксирует регрессию по содержимому
		// stdout.
		fmt.Println("ERR: " + err.Error())
		return
	}
	fmt.Println("OK")
}

// TestHelpViaSubprocess проверяет поведение справки сквозным запуском:
// -h обязан показывать usage и завершаться успешно при битом пути,
// невалидном JSON и пустом файле — ошибка конфигурации не должна мешать
// справке. Кейс «-c -h» проверяется юнит-тестом TestHelpAsFlagValue:
// распознавание справки выполняется на слое разбора флагов, а не по
// сырым токенам аргументов.
func TestHelpViaSubprocess(t *testing.T) {
	tests := []struct {
		name      string
		scenario  string
		wantOut   string // ожидаемая подстрока stdout; пусто — stdout должен быть пуст
		wantUsage bool   // ожидается ли usage на stderr
	}{
		{"-h при несуществующем пути — справка, не ошибка", "help_bad_path", "", true},
		{"-h при невалидном JSON — справка, не ошибка", "help_bad_json", "", true},
		{"-h при пустом файле — справка, не ошибка", "help_empty_file", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelpSubprocess$")
			cmd.Env = append(os.Environ(), helpScenarioEnv+"="+tt.scenario)

			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			require.NoError(t, cmd.Run()) // код выхода 0 во всех сценариях

			if tt.wantOut != "" {
				assert.Contains(t, stdout.String(), tt.wantOut)
			} else {
				assert.Empty(t, stdout.String(), "на stdout не должно быть вывода")
			}
			// Маркер регрессии helpRequested: дочерний процесс дошёл до конца
			// readApplicationConfig, то есть справка не сработала.
			assert.NotContains(t, stdout.String(), "ERR:")
			if tt.wantUsage {
				assert.NotEmpty(t, stderr.String(), "ожидался вывод справки")
			} else {
				assert.Empty(t, stderr.String(), "справка не ожидалась")
			}
		})
	}
}
