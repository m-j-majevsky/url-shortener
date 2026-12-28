// Package repository реализует хранилища сервиса: PostgreSQL на pgx v5
// и локальное in-memory с опцией сохранения состояния в файл.
package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type (
	// Идея введения интерфейса dbtx в этом пакете подсмотрена у Рафаэля Мустафина:
	// https://github.com/Bazys/practicum-webinars/blob/master/videos/repository.go#L20 и далее
	//
	// dbtx - минимальный набор методов для работы с БД.
	//
	// Его реализуют _и_ настоящий пул *pgxpool.Pool, _и_ мок pgxmock.PgxConnIface,
	// поэтому репозиторий легко покрывать unit-тестами без живой БД.
	//
	// Важно: возвращаются типы из пакета pgx (pgx.Rows, pgx.Row),
	// а не специфичные для пула - это и позволяет подменять реализацию.
	//
	// Интерфейс сделан приватным для пакета repository, так как он не нужен снаружи пакета
	// и, как сказано выше, введен для упрощения кода хранилища и тестов.
	//
	// Сделав интерфейс приватным мы также избегаем просачивания наружу пакета
	// внутренних типов pgx и pgconn.
	dbtx interface {
		Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
		Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
		Ping(ctx context.Context) error
		Begin(ctx context.Context) (pgx.Tx, error)
	}

	pgStorage struct {
		db dbtx
	}
)

// NewPgStorage принимает *pgxpool.Pool, который реализует dbtx.
func NewPgStorage(db dbtx) *pgStorage {
	return &pgStorage{
		db: db,
	}
}

// Store сохраняет (токен, URL, пользователь). Конфликт по original_url возвращает
// ErrOriginalURLExists со старым токеном (в том числе для удалённых записей),
// по токену — ErrTokenTaken.
func (s *pgStorage) Store(ctx context.Context, token, longURL, userID string) error {
	// Важно: ON CONFLICT срабатывает _только_ для original_url.
	// Конфликты по token будут падать в ошибку, которую мы обработаем ниже.
	const q = `INSERT INTO shorten_urls (token, original_url, user_id) 
			   VALUES ($1, $2, $3)
			   ON CONFLICT (original_url) DO UPDATE 
			   SET original_url = EXCLUDED.original_url 
			   RETURNING token, (xmax = 0) AS was_insert`

	var userUIID pgtype.UUID
	if err := userUIID.Scan(userID); err != nil {
		return fmt.Errorf("неверный формат ID пользователя %q: %w", userID, err)
	}

	var returnedToken string
	row := s.db.QueryRow(ctx, q, token, longURL, userUIID)
	var wasInsert bool
	if err := row.Scan(&returnedToken, &wasInsert); err != nil {
		// Различаем по коду PG нарушение уникальности и прочие ошибки
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation {
			// Сработало ограничение уникальности
			if strings.ToLower(pgErr.ConstraintName) == "shorten_urls_token_key" {
				return NewErrTokenTaken(token)
			}

			// Если вдруг конфликт по другому ограничению, которое мы не ожидали
			return fmt.Errorf("неожиданный конфликт ограничения %s: %w", pgErr.ConstraintName, err)
		}

		// Прочие ошибки
		return fmt.Errorf("ошибка записи в БД: %w", err)
	}

	// Если мы здесь, значит либо INSERT прошел успешно, либо сработал ON CONFLICT (DO UPDATE)
	//
	// Признаком ON CONFLICT считаем wasInsert = false
	// xmax = 0 только у свежевставленной строки;
	// после DO UPDATE (даже холостого) xmax ненулевой — была перезапись
	if !wasInsert {
		return NewErrOriginalURLExists(returnedToken, longURL)
	}

	return nil
}

// Resolve возвращает URL по токену: удалённый — ErrTokenIsDeleted,
// несуществующий — ErrTokenNotFound.
func (s *pgStorage) Resolve(ctx context.Context, token string) (string, error) {
	const q = `SELECT original_url, is_deleted
	           FROM shorten_urls
	           WHERE token = $1`

	var url string
	var isDeleted bool
	err := s.db.QueryRow(ctx, q, token).Scan(&url, &isDeleted)

	if errors.Is(err, pgx.ErrNoRows) {
		return "", NewErrTokenNotFound(token)
	}

	if err != nil {
		return "", fmt.Errorf("ошибка запроса URL по токену %s: %w", token, err)
	}

	if isDeleted {
		return "", NewErrTokenIsDeleted(token)
	}

	return url, nil
}

// Ping проверяет доступность БД.
func (s *pgStorage) Ping(ctx context.Context) error {
	return s.db.Ping(ctx)
}

// BatchStore сохраняет пакет записей в одной транзакции с подготовленным
// запросом. Конфликт по original_url возвращает существующий токен
// в элементе результата с признаком ConflictedURL, конфликт по токену —
// признак ConflictedToken.
//
// Важно: гарантировать уникальность StoreBatch.Token среди элементов
// параметра batch — это ответственность вызывающего кода!
func (s *pgStorage) BatchStore(ctx context.Context, batchReq StoreBatch, userID string) (StoreBatch, error) {
	if len(batchReq) == 0 {
		return StoreBatch{}, nil
	}

	var userUIID pgtype.UUID
	if err := userUIID.Scan(userID); err != nil {
		return StoreBatch{}, fmt.Errorf("неверный формат ID пользователя %q: %w", userID, err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return StoreBatch{}, fmt.Errorf("ошибка создания транзакции: %w", err)
	}
	// Откат по умолчанию, будет перезаписан Commit, если всё ок
	defer func() { _ = tx.Rollback(ctx) }()

	const qStoreName = "batch_store"
	// Важно: ON CONFLICT срабатывает _только_ для original_url.
	// Конфликты по token будут падать в ошибку, которую мы обработаем ниже.
	const qStore = `INSERT INTO shorten_urls (token, original_url, user_id) 
					VALUES ($1, $2, $3)
					ON CONFLICT (original_url) DO UPDATE 
			        SET original_url = EXCLUDED.original_url 
					RETURNING token, (xmax = 0) AS was_insert`

	if _, err = tx.Prepare(ctx, qStoreName, qStore); err != nil {
		return StoreBatch{}, fmt.Errorf("ошибка подготовки запроса: %w", err)
	}

	batchRes := make(StoreBatch, len(batchReq))
	copy(batchRes, batchReq)

	for i := range batchRes {
		item := &batchRes[i]

		row := tx.QueryRow(ctx, qStoreName, item.Token, item.OriginalURL, userUIID)

		var returnedToken string
		var wasInsert bool
		if err := row.Scan(&returnedToken, &wasInsert); err != nil {
			// Различаем по коду PG нарушение уникальности shorten_urls_token_key и прочие ошибки
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.UniqueViolation {
				// Сработало ограничение уникальности
				if strings.ToLower(pgErr.ConstraintName) == "shorten_urls_token_key" {
					item.ConflictedToken = true
					continue
				}

				// Если вдруг конфликт по другому ограничению, которое мы не ожидали - падаем
				return StoreBatch{}, fmt.Errorf("неожиданный конфликт ограничения %s: %w", pgErr.ConstraintName, err)
			}

			// Прочие ошибки считаем критичными для транзакции
			return StoreBatch{}, fmt.Errorf("ошибка записи в БД: %w", err)
		}

		// Если мы здесь, значит либо INSERT прошел успешно, либо сработал ON CONFLICT (DO UPDATE)
		//
		// Признаком ON CONFLICT считаем wasInsert = false
		// xmax = 0 только у свежевставленной строки;
		// после DO UPDATE (даже холостого) xmax ненулевой — была перезапись
		if !wasInsert {
			// Такую запись в батче помечаем для дальнейшей обработки в вызывающем коде
			item.ConflictedURL = true
			item.Token = returnedToken
		}
	} // for

	if err := tx.Commit(ctx); err != nil {
		return StoreBatch{}, fmt.Errorf("ошибка завершения транзакции: %w", err)
	}

	return MayBeAddErrors(batchRes)
}

// DeleteByTokens жёстко удаляет записи по токенам в одной транзакции.
func (s *pgStorage) DeleteByTokens(ctx context.Context, tokens []string) error {
	if len(tokens) == 0 {
		return nil
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("ошибка создания транзакции: %w", err)
	}
	// Откат из-за ошибки. Commit ниже завершает tx, и тогда Rollback вернёт
	// pgconn.ErrTxClosed — это нормально, ошибку игнорируем.
	defer func() { _ = tx.Rollback(ctx) }()

	const qDelete = "batch_delete"
	if _, err = tx.Prepare(ctx, qDelete, `DELETE FROM shorten_urls WHERE token = $1`); err != nil {
		return fmt.Errorf("ошибка подготовки запроса: %w", err)
	}

	for _, tok := range tokens {
		if _, err = tx.Exec(ctx, qDelete, tok); err != nil {
			return fmt.Errorf("ошибка удаления из БД: %w", err)
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("ошибка завершения транзакции: %w", err)
	}

	return nil
}

// CheckUserExists проверяет существование пользователя по ID.
func (s *pgStorage) CheckUserExists(ctx context.Context, userID string) (exists bool, err error) {
	const q = `SELECT EXISTS(SELECT 1 FROM users WHERE id = $1)`

	var userUIID pgtype.UUID
	if err := userUIID.Scan(userID); err != nil {
		return false, fmt.Errorf("неверный формат ID пользователя %q: %w", userID, err)
	}

	err = s.db.QueryRow(ctx, q, userUIID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("ошибка запроса пользователя с ID = %v: %w", userID, err)
	}

	return exists, nil
}

// CreateUser регистрирует пользователя и возвращает его UUID.
func (s *pgStorage) CreateUser(ctx context.Context) (string, error) {
	const q = `INSERT INTO users DEFAULT VALUES RETURNING id`

	var id pgtype.UUID
	if err := s.db.QueryRow(ctx, q).Scan(&id); err != nil {
		return "", fmt.Errorf("ошибка добавления пользователя в БД: %w", err)
	}

	return id.String(), nil
}

// ListUserURLs возвращает не удалённые URL пользователя.
func (s *pgStorage) ListUserURLs(ctx context.Context, userID string) (UserURLs, error) {
	const q = `SELECT token, original_url
               FROM shorten_urls
               WHERE user_id = $1 AND is_deleted <> TRUE`

	var userUIID pgtype.UUID
	if err := userUIID.Scan(userID); err != nil {
		return UserURLs{}, fmt.Errorf("неверный формат ID пользователя %q: %w", userID, err)
	}

	rows, err := s.db.Query(ctx, q, userUIID)
	if err != nil {
		return UserURLs{}, fmt.Errorf("ошибка запроса по URL для пользователя c ID %q: %w", userID, err)
	}
	defer rows.Close()

	userURLs, err := pgx.CollectRows(rows, pgx.RowToStructByName[UserURL])
	if err != nil {
		return UserURLs{}, fmt.Errorf("ошибка обработки ответа от хранилища: %w", err)
	}

	return userURLs, nil
}

// MarkUserURLsDeleted помечает токены пользователя удалёнными (is_deleted = TRUE).
func (s *pgStorage) MarkUserURLsDeleted(ctx context.Context, batch ToMarkDeletedReqBatch) error {
	if len(batch) == 0 {
		return nil
	}

	var args []any
	var parts []string
	var userUIID pgtype.UUID

	for i, u := range batch {
		idx := i * 2
		parts = append(parts, fmt.Sprintf("($%d, $%d::uuid)", idx+1, idx+2))

		if err := userUIID.Scan(u.UserID); err != nil {
			return fmt.Errorf("неверный формат ID пользователя %q: %w", u.UserID, err)
		}
		args = append(args, u.Token, userUIID)
	}

	qMarkDeleted := `UPDATE shorten_urls AS u
		             SET is_deleted = TRUE
		             FROM (VALUES ` + strings.Join(parts, ", ") + `) AS v(token, user_id)
		             WHERE u.token = v.token AND u.user_id = v.user_id`

	if _, err := s.db.Exec(ctx, qMarkDeleted, args...); err != nil {
		return fmt.Errorf("ошибка выполнения запроса: %w", err)
	}

	return nil
}

// Stats возвращает количество активных (не удалённых) URL
// и число пользователей. Активными считаются строки с is_deleted = FALSE:
// мягко удалённые записи в счётчик URL не попадают, пользовательский
// счётчик при этом не меняется — удаление ссылок не трогает таблицу users.
// Оба счётчика читаются одним запросом с подзапросами —
// один round-trip вместо двух.
func (s *pgStorage) Stats(ctx context.Context) (urls, users int, err error) {
	const q = `SELECT (SELECT count(*) FROM shorten_urls WHERE is_deleted <> TRUE),
	           (SELECT count(*) FROM users)`

	if err := s.db.QueryRow(ctx, q).Scan(&urls, &users); err != nil {
		return 0, 0, fmt.Errorf("ошибка запроса статистики: %w", err)
	}

	return urls, users, nil
}
