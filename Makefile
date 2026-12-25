# ============================================================================
# Makefile для проекта url-shortener
#
# Использование (кратко):
# make all                               # проверит код, соберёт, прогонит тесты
# make cover                             # покажет итоговый процент без моков
# make test-pkg PKG=./internal/handler   # тесты одного пакета
#
# Использование (подробно):
#   make build                           # собрать бинарник в ./bin/shortener (с заливкой build-информации)
#   make run                             # собрать и запустить (нужны env-переменные или флаги)
#   make test                            # запустить все тесты (без интеграционных)
#   make test-integration                # интеграционные тесты (нужен Docker с postgres:16-alpine)
#   make test-pkg PKG=./internal/handler # запустить тесты конкретного пакета
#   make test-v                          # запустить все тесты с verbose-выводом
#   make cover                           # итоговый процент покрытия (без моков, cmd, migrations)
#   make cover-html                      # HTML-отчёт покрытия (без моков, cmd, migrations)
#   make mocks                           # сгенерировать моки через mockery
#   make generate                        # сгенерировать Reset() по маркерам `// generate:reset`
#   make tidy                            # go mod tidy
#   make fmt                             # gofmt -s -w по всем файлам проекта
#   make fmt-imports                     # gofmt + goimports (автоустановка goimports)
#   make fmt-check                       # проверить все файлы без правки (для CI)
#   make vet                             # статический анализ
#   make lint                            # fmt-imports + vet
#   make clean                           # удалить бинарник и файлы покрытия
#   make all                             # lint + build + test
#   make bench                           # прогнать бенчмарки (encoding, service, repository, handler)
#   make loadgen                         # собрать генератор нагрузки в ./bin/loadgen
#   make staticlint                      # собрать и прогнать статический анализатор
#   make proto                           # сгенерировать Go-код из api/shortener.proto
#   make proto-deps                      # установить protoc-плагины (зафиксированные версии)
#
# Миграции не требуют отдельной цели: SQL-скрипты встроены в бинарник
# (go:embed в migrations/migrate.go) и накатываются автоматически при старте
# (cmd/shortener/main.go вызывает migrations.RunMigrations с DSN из конфига).
# ============================================================================

BINARY   := bin/shortener
MAIN_PKG := ./cmd/shortener

# Статический анализатор: сам линтер не проверяет собственный main-пакет —
# его граф зависимостей (x/tools, staticcheck) огромен и не является кодом проекта.
# Список пакетов разбит на две группы: multichecker за один прогон грузит полный
# граф зависимостей всех перечисленных пакетов (с типами и синтаксисом), и
# объединённый список не помещается в память — процесс убивается OOM-killer'ом
# (make печатает Killed). Группы подобраны так, чтобы каждый прогон умещался
# по отдельности (проверено): основной граф проекта и граф cmd/reset,
# тянущий golang.org/x/tools.
STATICLINT        := bin/staticlint
STATICLINT_PKGS_0 := ./internal/...
STATICLINT_PKGS_1 := ./cmd/shortener ./cmd/loadgen 
STATICLINT_PKGS_2 := ./migrations ./pkg/...
STATICLINT_PKGS_3 := ./cmd/reset

# Инструменты форматирования
GOFMT     := gofmt
GOIMPORTS := goimports

# gRPC-кодогенерация: компилятор protoc ставится системно (v32+ для edition 2023),
# Go-плагины — через go install, версии зафиксированы для воспроизводимости.
# Сгенерированные файлы (api/shortener.pb.go, api/shortener_grpc.pb.go)
# коммитятся в репозиторий и не редактируются вручную.
PROTOC               := protoc
PROTOC_GEN_GO_VER    := v1.36.6
PROTOC_GRPC_GO_VER   := v1.5.1
PROTOC_GEN_GO        := protoc-gen-go
PROTOC_GEN_GO_GRPC   := protoc-gen-go-grpc
COVER    := coverage.out
COVER_F  := coverage_filtered.out

# Пакеты, исключаемые из подсчёта покрытия
COVER_EXCLUDE := -e '/mocks/' -e '/cmd/shortener/' -e '/migrations/'

# Сборочная информация: версия (из git или fallback), дата сборки в UTC
# (RFC 3339) и короткий хеш коммита. При отсутствии git-репозитория COMMIT
# остаётся пустым — при выводе при старте пустые значения показываются как
# "N/A" (см. buildInfo в cmd/shortener/main.go), сборка без заливки различима.
VERSION    := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
BUILD_DATE := $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null)
LDFLAGS    := -X main.buildVersion=$(VERSION) -X main.buildDate=$(BUILD_DATE) -X main.buildCommit=$(COMMIT)

.PHONY: all build run test test-integration test-pkg test-v cover cover-html mocks generate tidy fmt fmt-imports fmt-check vet lint bench loadgen staticlint proto proto-deps clean

# ---- Комплексные цели ----

all: lint build test

# ---- Сборка ----

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) $(MAIN_PKG)

run: build
	./$(BINARY)

# ---- Тесты ----

test:
	go test ./...

# Интеграционные тесты живут под build-тегом integration и требуют
# поднятого PostgreSQL (см. internal/repository/pg_storage_integration_test.go)
test-integration:
	go test -tags=integration -cover ./internal/repository/

test-v:
	go test -v ./...

test-pkg:
	go test -v -cover $(PKG)

# ---- Покрытие ----

cover:
	go test -coverprofile=$(COVER) ./...
	grep -v $(COVER_EXCLUDE) $(COVER) > $(COVER_F)
	go tool cover -func=$(COVER_F) | tail -1
	rm -f $(COVER_F)

cover-html:
	go test -coverprofile=$(COVER) ./...
	grep -v $(COVER_EXCLUDE) $(COVER) > $(COVER_F)
	go tool cover -html=$(COVER_F)
	rm -f $(COVER_F)

# ---- Моки ----

mocks:
	mockery

# ---- Генератор Reset ----

# Утилита cmd/reset обходит пакеты проекта и генерирует методы Reset()
# для структур с маркером `// generate:reset` (файлы reset.gen.go).
# Запуск вручную после изменения помеченных структур — по аналогии с mocks:
# сгенерированные файлы коммитятся, а не собираются на лету.
# Короткий прогон — go run; go build не нужен, утилита одноразовая.
generate:
	go run ./cmd/reset .

# ---- gRPC: кодогенерация ----

# Установка protoc-плагинов, если их нет в PATH (по аналогии с fmt-imports).
proto-deps:
	@command -v $(PROTOC_GEN_GO) >/dev/null 2>&1 || go install google.golang.org/protobuf/cmd/$(PROTOC_GEN_GO)@$(PROTOC_GEN_GO_VER)
	@command -v $(PROTOC_GEN_GO_GRPC) >/dev/null 2>&1 || go install google.golang.org/grpc/cmd/$(PROTOC_GEN_GO_GRPC)@$(PROTOC_GRPC_GO_VER)

# Перегенерация Go-кода из api/shortener.proto.
# paths=source_relative — файлы кладутся рядом с proto (в api/);
# default_api_level=API_OPAQUE — Opaque API, как в уроке курса.
# Требуется protoc v32+ (system-wide) и плагины из цели proto-deps.
proto: proto-deps
	$(PROTOC) \
		--go_out=. --go_opt=paths=source_relative \
		--go_opt=default_api_level=API_OPAQUE \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		api/shortener.proto

# ---- Модули ----

tidy:
	go mod tidy

# ---- Качество кода ----

# gofmt по всем файлам рекурсивно, включая файлы под build-тегами
# (в отличие от `go fmt ./...`). -s — упрощения кода; уберите флаг,
# если нужна строго каноничная gofmt-нотация без изменений логики выражений.
fmt:
	$(GOFMT) -s -w .

# goimports: всё то же + приведение импортов (удаление неиспользуемых,
# сортировка, автоимпорт). -local отделяет импорты самого модуля
# (github.com/m-j-majevsky/url-shortener) в третью группу.
# Утилита ставится один раз, если её нет в PATH.
fmt-imports:
	@command -v $(GOIMPORTS) >/dev/null 2>&1 || go install golang.org/x/tools/cmd/goimports@latest
	$(GOIMPORTS) -local github.com/m-j-majevsky/url-shortener -w .

# Проверка без правки: печатает файлы, НЕ прошедшие форматирование.
# Пустой вывод = все файлы прошли. Удобно для CI и для сверки вручную.
fmt-check:
	@out="$$( $(GOFMT) -l . )"; [ -z "$$out" ] || { echo "Не отформатированы:"; echo "$$out"; exit 1; }
	@out="$$( $(GOIMPORTS) -l -local github.com/m-j-majevsky/url-shortener . 2>/dev/null || $(GOIMPORTS) -l . )"; [ -z "$$out" ] || { echo "Импорты не в порядке:"; echo "$$out"; exit 1; }

vet:
	go vet ./...

lint: fmt-imports vet

# ---- Бенчмарки и нагрузочное тестирование ----

# Запуск бенчмарков по пакетам с bench-файлами (юнит-тесты исключены через -run='^$')
bench:
	go test -run='^$$' -bench=. -benchmem ./internal/encoding ./internal/service ./internal/repository ./internal/handler

# Сборка генератора нагрузки (использование: bin/loadgen -mode post -n 20000 -c 50 -warmup 5000)
loadgen:
	go build -o bin/loadgen ./cmd/loadgen

# Сборка и прогон собственного статического анализатора (см. cmd/staticlint).
staticlint:
	go build -o $(STATICLINT) ./cmd/staticlint
	$(STATICLINT) $(STATICLINT_PKGS_0)
	$(STATICLINT) $(STATICLINT_PKGS_1)
	$(STATICLINT) $(STATICLINT_PKGS_2)
	$(STATICLINT) $(STATICLINT_PKGS_3)

# ---- Очистка ----


clean:
	rm -f $(BINARY) $(STATICLINT) $(COVER) $(COVER_F)
