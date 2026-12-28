// Package config собирает конфигурацию сервиса: значения по умолчанию,
// файл конфигурации в формате JSON, флаги командной строки и переменные
// окружения. Приоритет источников (от низшего к высшему): дефолты,
// файл конфигурации, флаги, переменные окружения.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ApplicationConfig содержит все параметры работы сервиса.
type ApplicationConfig struct {
	LogLevel           string        // уровень логирования ("debug", "info", ...)
	ServerRunAddress   string        // адрес и порт запуска HTTP-сервера
	GRPCAddress        string        // адрес и порт запуска gRPC-сервера
	TargetBaseURL      string        // базовый URL сокращённых ссылок
	FileStoragePath    string        // путь к файлу сохранения состояния; пусто — файловое хранилище не используется
	DatabaseDSN        string        // строка подключения к PostgreSQL; пусто — PostgreSQL не используется
	CookieUserIDName   string        // имя cookie, в котором хранится JWT с ID пользователя, выданным клиенту
	SigningKey         []byte        // ключ подписания JWT
	CookieUserIDTTL    time.Duration // время жизни cookie, имя которого хранится в CookieUserIDName
	EnableHTTPS        bool          // включать TLS: флаг -s / переменная ENABLE_HTTPS — запускать сервер через ListenAndServeTLS
	TrustedSubnet      string        // CIDR доверенной подсети: флаг -t / переменная TRUSTED_SUBNET; пусто — подсеть не задана
	TrustedSubnetNet   *net.IPNet    // подсеть из TrustedSubnet, разобранная на слое чтения; nil — подсеть не задана
	TrustedProxies     string        // список доверенных прокси через запятую (IP или CIDR): флаг -p / переменная TRUSTED_PROXIES; пусто — список не задан
	TrustedProxiesNets []*net.IPNet  // сети из TrustedProxies, разобранные на слое чтения; nil — список не задан
	AuditFile          string        // путь к файлу-приёмнику аудита; пусто — аудит в файл отключён
	AuditURL           string        // URL удалённого приёмника аудита; пусто — аудит на удалённый сервер отключён
	DeadLetterLogFile  string        // путь к dead-letter-файлу — журналу потерянных пар (токен, пользователь)
}

// LoadApplicationConfig загружает конфигурацию из файла конфигурации,
// флагов командной строки и переменных окружения и проверяет, что
// обязательные параметры заданы.
//
// Конфигурация разделена на два слоя:
//   - readApplicationConfig — слой чтения: считывает значения из файла
//     конфигурации, флагов и env, не валидируя их содержимое (исключения —
//     параметры, требующие интерпретации на слое чтения: ENABLE_HTTPS как
//     bool, TRUSTED_SUBNET как CIDR и TRUSTED_PROXIES как список сетей);
//   - validateApplicationConfig — слой валидации: проверяет, что обязательные
//     параметры непусты, и возвращает итоговую структуру или ошибку.
//
// Такое разделение позволяет менять логику валидации, не затрагивая слой чтения,
// и наоборот — например, если в будущем пустое значение станет допустимым
// для какого-то параметра, изменится только валидация.
func LoadApplicationConfig() (ApplicationConfig, error) {
	cfg, err := readApplicationConfig(os.Args[1:])
	if err != nil {
		return cfg, err
	}
	return validateApplicationConfig(cfg)
}

// envOr возвращает значение переменной окружения, если она задана
// и не пуста, иначе — fallback.
func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// fileConfig — снимок конфигурационного файла. Поля-указатели отличают
// «ключ отсутствует» от «ключ равен нулевому значению»: отсутствие ключа
// не ошибка, значение просто берётся из следующего по приоритету источника.
//
// Ключ signing_key — секрет. Предпочтительный канал для секрета —
// переменная окружения SIGNING_KEY. Поддержка файла добавлена ради
// единообразия опций; env перекрывает файл штатным приоритетом.
// В файл не включены значения, не параметризуемые извне
// (CookieUserIDTTL).
type fileConfig struct {
	ServerAddress   *string `json:"server_address"`    // аналог флага -a / переменной SERVER_ADDRESS
	GRPCAddress     *string `json:"grpc_address"`      // аналог флага -g / переменной GRPC_ADDRESS
	BaseURL         *string `json:"base_url"`          // аналог флага -b / переменной BASE_URL
	LogLevel        *string `json:"log_level"`         // аналог флага -l / переменной LOG_LEVEL
	FileStoragePath *string `json:"file_storage_path"` // аналог флага -f / переменной FILE_STORAGE_PATH
	DatabaseDSN     *string `json:"database_dsn"`      // аналог флага -d / переменной DATABASE_DSN
	CookieUserID    *string `json:"cookie_user_id"`    // аналог флага -u / переменной COOKIE_USER_ID
	EnableHTTPS     *bool   `json:"enable_https"`      // аналог флага -s / переменной ENABLE_HTTPS
	TrustedSubnet   *string `json:"trusted_subnet"`    // аналог флага -t / переменной TRUSTED_SUBNET
	TrustedProxies  *string `json:"trusted_proxies"`   // аналог флага -p / переменной TRUSTED_PROXIES
	AuditFile       *string `json:"audit_file"`        // аналог флага -audit-file / переменной AUDIT_FILE
	AuditURL        *string `json:"audit_url"`         // аналог флага -audit-url / переменной AUDIT_URL
	DeadLetterFile  *string `json:"dead_letter_file"`  // аналог флага -dead-letter-file / переменной DEAD_LETTER_FILE
	SigningKey      *string `json:"signing_key"`       // аналог переменной SIGNING_KEY (флага нет)
}

// loadFileConfig читает и разбирает файл конфигурации. Пустой путь означает,
// что файл конфигурации не задан: возвращается пустой снимок — все ключи
// отсутствуют, файловый слой прозрачен.
//
// Разбор строгий: невалидный JSON, неизвестный ключ или значение неверного
// типа — ошибка запуска. Отсутствие ключа ошибкой не считается:
// файл — источник с наименьшим приоритетом,
// незаданный ключ просто не задаёт значения. Пустой (после TrimSpace)
// файл — ошибка запуска: путь задан явно, молча пропускать его нельзя.
func loadFileConfig(path string) (*fileConfig, error) {
	if path == "" {
		return &fileConfig{}, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("конфигурационный файл %q: %w", path, err)
	}

	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("конфигурационный файл %q: файл пуст", path)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var fc fileConfig
	err = dec.Decode(&fc)
	if err != nil {
		return nil, fmt.Errorf("конфигурационный файл %q: %w", path, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("конфигурационный файл %q: после JSON-объекта найдены лишние данные", path)
	}
	return &fc, nil
}

// orString возвращает значение из файла, если ключ присутствовал,
// иначе — fallback.
func orString(v *string, fallback string) string {
	if v != nil {
		return *v
	}
	return fallback
}

// orBool — аналог orString для bool-полей файла конфигурации.
func orBool(v *bool, fallback bool) bool {
	if v != nil {
		return *v
	}
	return fallback
}

// registerConfigPathFlags регистрирует флаги пути к файлу конфигурации.
// Флаг -config — полный синоним -c (в пакете flag это независимые флаги;
// при передаче обоих действует последний). Регистрируются в обоих проходах:
// в pre-scan, чтобы путь был известен до основного парсинга, и в основном,
// чтобы флаги были видны в -h и не считались неизвестными.
func registerConfigPathFlags(fs *flag.FlagSet, path *string) {
	fs.StringVar(path, "c", "", "путь к файлу конфигурации в формате JSON")
	fs.StringVar(path, "config", "", "путь к файлу конфигурации в формате JSON (синоним -c)")
}

// registerFlags регистрирует все опционные флаги: значения кладутся в cfg,
// дефолты берутся из def. Набор флагов общий для pre-scan и основного
// парсинга: флаг, не зарегистрированный в pre-scan, оборвал бы разбор
// до встречи -c, и путь к файлу зависел бы от порядка аргументов.
func registerFlags(fs *flag.FlagSet, cfg, def *ApplicationConfig) {
	fs.StringVar(&cfg.ServerRunAddress, "a", def.ServerRunAddress, "адрес и порт для запуска сервера")
	fs.StringVar(&cfg.GRPCAddress, "g", def.GRPCAddress, "адрес и порт для запуска gRPC-сервера")
	fs.StringVar(&cfg.TargetBaseURL, "b", def.TargetBaseURL, "базовый путь целевого URL")
	fs.StringVar(&cfg.LogLevel, "l", def.LogLevel, "уровень логирования")
	fs.StringVar(&cfg.DatabaseDSN, "d", def.DatabaseDSN, "строка подключения к базе данных")
	fs.StringVar(&cfg.FileStoragePath, "f", def.FileStoragePath, "путь к файлу сохранённого состояния хранилища")
	fs.StringVar(&cfg.CookieUserIDName, "u", def.CookieUserIDName, "имя куки с идентификатором пользователя")
	fs.BoolVar(&cfg.EnableHTTPS, "s", def.EnableHTTPS, "запускать сервер с поддержкой HTTPS (TLS)")
	fs.StringVar(&cfg.TrustedSubnet, "t", def.TrustedSubnet, "CIDR доверенной подсети; пусто — /api/internal/stats закрыт для всех")
	fs.StringVar(&cfg.TrustedProxies, "p", def.TrustedProxies, "список доверенных прокси через запятую (IP или CIDR); пусто — список не задан")
	fs.StringVar(&cfg.AuditFile, "audit-file", def.AuditFile, "путь к файловому приёмнику аудита; пустое значение отключает файловый аудит")
	fs.StringVar(&cfg.AuditURL, "audit-url", def.AuditURL, "URL удалённого приёмника аудита; пустое значение отключает удалённый аудит")
	fs.StringVar(&cfg.DeadLetterLogFile, "dead-letter-file", def.DeadLetterLogFile, "путь к dead-letter-файлу — журналу потерянных пар (токен, пользователь)")
}

// readApplicationConfig — слой чтения: считывает значения из файла
// конфигурации, флагов командной строки и переменных окружения.
// Приоритет источников (от низшего к высшему):
//  1. жёстко заданные значения по умолчанию;
//  2. файл конфигурации — путь задаётся флагом -c / -config или переменной
//     окружения CONFIG (env сильнее флага — единообразно с остальными
//     опциями);
//  3. флаги командной строки — парсятся с дефолтами, в которые уже
//     подставлены значения файла;
//  4. переменные окружения — перекрывают флаги.
//
// Реализация двухпроходная: значения файла нужны до основного парсинга —
// как дефолты флагов, поэтому флаги разбираются дважды. Первый проход
// (pre-scan) определяет путь к файлу и запрос справки; его ошибки игнорируются —
// те же некорректные флаги во втором проходе дадут привычное сообщение
// и завершение процесса. Правило «флаг перекрывает файл» реализуется
// бесплатно: значения файла подставляются в дефолты флагов, дальше
// работает штатный flag.Parse.
//
// Слой не валидирует значения — пустая строка считается валидным
// результатом чтения.
func readApplicationConfig(args []string) (ApplicationConfig, error) {
	// Шаг 0: pre-scan — определяем путь к файлу конфигурации.
	// Дефолты нулевые: на этом проходе важен только путь.
	fsScan := flag.NewFlagSet("shortener", flag.ContinueOnError)
	fsScan.SetOutput(io.Discard)
	var scanCfg, scanDef ApplicationConfig
	registerFlags(fsScan, &scanCfg, &scanDef)
	var scannedPath string
	registerConfigPathFlags(fsScan, &scannedPath)

	// Справка определяется по результату разбора флагов, а не по сырым
	// токенам: булевы -h / -help регистрируются только в pre-scan —
	// в основном проходе они остаются незарегистрированными, и flag-пакет
	// сам печатает usage и завершает процесс с кодом 0. Если -h оказался
	// значением другого флага (например, в "-c -h"), value-флаг его
	// поглощает, справка не считается запрошенной — файл конфигурации
	// будет прочитан.
	var scanHelp, scanHelpLong bool
	fsScan.BoolVar(&scanHelp, "h", false, "показать справку")
	fsScan.BoolVar(&scanHelpLong, "help", false, "показать справку (синоним -h)")
	_ = fsScan.Parse(args)

	helpRequested := scanHelp || scanHelpLong

	// Переменная окружения CONFIG перекрывает флаг -c / -config.
	configPath := envOr("CONFIG", scannedPath)

	// Шаг 1: жёстко заданные значения по умолчанию, поверх — значения
	// файла конфигурации; получившееся станет дефолтами флагов.
	const (
		defaultLogLevel   = "info"
		defaultRunAddr    = ":8080"
		defaultGRPCAddr   = ":32000"
		defaultBaseURL    = "http://localhost:8080"
		defaultCookieName = "user_id_jwt"
	)

	// Дефолт пути dead-letter-файла вычисляется, а не задаётся константой:
	// os.TempDir учитывает переменную окружения TMPDIR. Путь абсолютный —
	// файл не зависит от рабочей директории процесса (важно под systemd
	// и в контейнерах, где рабочая директория может оказаться недоступной).
	defaultDeadLetterFile := filepath.Join(os.TempDir(), "emergency_dead_letter.log")

	// Файл читается до основного парсинга, но не при запросе справки:
	// -h не запускает сервер, значения ей не нужны, и справка должна
	// работать даже при битом пути к конфигурационному файлу.
	var fc *fileConfig
	if helpRequested {
		fc = &fileConfig{}
	} else {
		var err error
		if fc, err = loadFileConfig(configPath); err != nil {
			return ApplicationConfig{}, err
		}
	}

	def := ApplicationConfig{
		LogLevel:          orString(fc.LogLevel, defaultLogLevel),
		ServerRunAddress:  orString(fc.ServerAddress, defaultRunAddr),
		GRPCAddress:       orString(fc.GRPCAddress, defaultGRPCAddr),
		TargetBaseURL:     orString(fc.BaseURL, defaultBaseURL),
		CookieUserIDName:  orString(fc.CookieUserID, defaultCookieName),
		FileStoragePath:   orString(fc.FileStoragePath, ""),
		DatabaseDSN:       orString(fc.DatabaseDSN, ""),
		DeadLetterLogFile: orString(fc.DeadLetterFile, defaultDeadLetterFile),
		AuditFile:         orString(fc.AuditFile, ""),
		AuditURL:          orString(fc.AuditURL, ""),
		EnableHTTPS:       orBool(fc.EnableHTTPS, false),
		TrustedSubnet:     orString(fc.TrustedSubnet, ""),
		TrustedProxies:    orString(fc.TrustedProxies, ""),
	}

	// Шаг 2: основной парсинг флагов. ExitOnError сохраняет прежнее поведение
	// глобального flag.Parse: ошибка разбора — usage в stderr и код выхода 2,
	// -h — usage и код выхода 0. Значения -c / -config здесь не нужны
	// (путь уже проанализирован pre-scan), но флаги должны быть зарегистрированы.
	fs := flag.NewFlagSet("shortener", flag.ExitOnError)
	var cfg ApplicationConfig
	registerFlags(fs, &cfg, &def)
	registerConfigPathFlags(fs, new(string))
	_ = fs.Parse(args)

	// Шаг 3: переменные окружения перекрывают флаги.
	cfg.LogLevel = envOr("LOG_LEVEL", cfg.LogLevel)
	cfg.ServerRunAddress = envOr("SERVER_ADDRESS", cfg.ServerRunAddress)
	cfg.GRPCAddress = envOr("GRPC_ADDRESS", cfg.GRPCAddress)
	cfg.TargetBaseURL = envOr("BASE_URL", cfg.TargetBaseURL)
	cfg.DatabaseDSN = envOr("DATABASE_DSN", cfg.DatabaseDSN)
	cfg.FileStoragePath = envOr("FILE_STORAGE_PATH", cfg.FileStoragePath)
	cfg.CookieUserIDName = envOr("COOKIE_USER_ID", cfg.CookieUserIDName)
	cfg.AuditFile = envOr("AUDIT_FILE", cfg.AuditFile)
	cfg.AuditURL = envOr("AUDIT_URL", cfg.AuditURL)
	cfg.DeadLetterLogFile = envOr("DEAD_LETTER_FILE", cfg.DeadLetterLogFile)
	cfg.TrustedSubnet = envOr("TRUSTED_SUBNET", cfg.TrustedSubnet)
	cfg.TrustedProxies = envOr("TRUSTED_PROXIES", cfg.TrustedProxies)

	// Ключ подписи JWT: env перекрывает файл, флагом не параметризуется.
	// Валидация требует непустого значения; хардкод по умолчанию
	// подставляется в cmd/shortener при ErrEmptySigningKey.
	cfg.SigningKey = []byte(envOr("SIGNING_KEY", orString(fc.SigningKey, "")))

	// ENABLE_HTTPS — параметр, требующий интерпретации
	// на слое чтения (strconv.ParseBool), поэтому read-слой здесь
	// может возвращать ошибку.
	if envHTTPS := envOr("ENABLE_HTTPS", ""); envHTTPS != "" {
		enabled, err := strconv.ParseBool(envHTTPS)
		if err != nil {
			return cfg, fmt.Errorf("некорректное значение ENABLE_HTTPS %q: %w", envHTTPS, err)
		}
		cfg.EnableHTTPS = enabled
	}

	// TRUSTED_SUBNET — параметр, требующий интерпретации на слое чтения
	// (net.ParseCIDR). Пустое значение допустимо и означает «подсеть не
	// задана»: TrustedSubnetNet остаётся nil, и эндпоинт /api/internal/stats
	// закрыт для всех (см. инвариант пары в валидации). Невалидный CIDR —
	// ошибка запуска независимо от источника значения: разбор строки единый.
	if cfg.TrustedSubnet != "" {
		_, ipNet, err := net.ParseCIDR(cfg.TrustedSubnet)
		if err != nil {
			return cfg, fmt.Errorf("некорректное значение доверенной подсети %q: %w", cfg.TrustedSubnet, err)
		}
		cfg.TrustedSubnetNet = ipNet
	}

	// TRUSTED_PROXIES — параметр, требующий интерпретации на слое чтения
	// (net.ParseIP / net.ParseCIDR). Пустое значение или строка из одних
	// разделителей — «список не задан»: TrustedProxiesNets остаётся nil.
	// Пустой элемент внутри списка (лишняя запятая) пропускается — защита
	// от типовой опечатки; невалидный непустой элемент — ошибка запуска
	// независимо от источника значения: разбор строки единый.
	if cfg.TrustedProxies != "" {
		var nets []*net.IPNet
		for _, item := range strings.Split(cfg.TrustedProxies, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if ip := net.ParseIP(item); ip != nil {
				// Одиночный IP приводится к сети /32 (/128). To4/To16
				// нормализуют адрес: mapped-IPv4 (::ffff:x.x.x.x) попадёт
				// в IPv4-сеть корректно — это важно для барьера RemoteAddr.
				if ip.To4() != nil {
					nets = append(nets, &net.IPNet{IP: ip.To4(), Mask: net.CIDRMask(32, 32)})
				} else {
					nets = append(nets, &net.IPNet{IP: ip.To16(), Mask: net.CIDRMask(128, 128)})
				}
				continue
			}
			_, ipNet, err := net.ParseCIDR(item)
			if err != nil {
				return cfg, fmt.Errorf("некорректное значение доверенного прокси %q: %w", item, err)
			}
			nets = append(nets, ipNet)
		}
		cfg.TrustedProxiesNets = nets
	}

	// Значение по умолчанию, не параметризуемое извне
	cfg.CookieUserIDTTL = 24 * time.Hour

	return cfg, nil
}

// ErrEmptySigningKey — сигнальная (sentinel) ошибка: ключ подписи JWT
// не задан ни переменной окружения SIGNING_KEY, ни ключом signing_key
// файла конфигурации.
// Вызывающий код распознаёт её через errors.Is — например, cmd/shortener
// в этом случае подставляет резервный ключ по умолчанию.
var ErrEmptySigningKey = errors.New("SIGNING_KEY не задан (используйте переменную окружения SIGNING_KEY или ключ signing_key в файле конфигурации)")

// validateApplicationConfig — слой валидации: проверяет, что обязательные
// параметры заданы и непусты; дополнительно проверяет, что параметры доверенного
// транспорта заданы только парой. Возвращает конфигурацию без изменений
// или ошибку с описанием недостающего параметра.
func validateApplicationConfig(cfg ApplicationConfig) (ApplicationConfig, error) {
	if cfg.ServerRunAddress == "" {
		return cfg, fmt.Errorf("SERVER_ADDRESS не задан (используйте флаг -a, переменную окружения SERVER_ADDRESS или ключ server_address в файле конфигурации)")
	}
	if cfg.GRPCAddress == "" {
		return cfg, fmt.Errorf("GRPC_ADDRESS не задан (используйте флаг -g, переменную окружения GRPC_ADDRESS или ключ grpc_address в файле конфигурации)")
	}
	if cfg.TargetBaseURL == "" {
		return cfg, fmt.Errorf("BASE_URL не задан (используйте флаг -b, переменную окружения BASE_URL или ключ base_url в файле конфигурации)")
	}
	if cfg.LogLevel == "" {
		return cfg, fmt.Errorf("LOG_LEVEL не задан (используйте флаг -l, переменную окружения LOG_LEVEL или ключ log_level в файле конфигурации)")
	}
	if len(cfg.SigningKey) == 0 {
		return cfg, ErrEmptySigningKey
	}
	// Инвариант пары доверенного транспорта: TRUSTED_SUBNET и
	// TRUSTED_PROXIES задаются только вместе.
	if (cfg.TrustedSubnetNet == nil) != (len(cfg.TrustedProxiesNets) == 0) {
		if cfg.TrustedSubnetNet == nil {
			return cfg, fmt.Errorf("задан список доверенных прокси %q, но не задана доверенная подсеть: настройте оба параметра (TRUSTED_PROXIES и TRUSTED_SUBNET) или ни один", cfg.TrustedProxies)
		}
		return cfg, fmt.Errorf("задана доверенная подсеть %q, но не задан список доверенных прокси: одной настройки CIDR недостаточно — настройте оба параметра (TRUSTED_SUBNET и TRUSTED_PROXIES) или ни один", cfg.TrustedSubnet)
	}

	return cfg, nil
}
