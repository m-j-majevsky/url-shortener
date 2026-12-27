package auth

import "context"

// userIDKey — тип ключа контекста для ID пользователя. Объявлен как
// непортируемая структура: доступ к значению возможен только через
// WithUserID и UserIDFromContext — чужие пакеты не могут ни прочитать,
// ни подменить значение напрямую.
type userIDKey struct{}

// WithUserID кладёт ID пользователя в контекст. Вызывается middleware
// аутентификации транспортного слоя (HTTP или gRPC) после того, как
// пользователь был создан или подтверждён.
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userIDKey{}, userID)
}

// UserIDFromContext извлекает ID пользователя из контекста.
// Второй возврат — признак наличия значения: он позволяет транспортным
// слоям различать «значения нет» (нарушение контракта middleware)
// и «значение пусто» (валидный, но пустой идентификатор).
func UserIDFromContext(ctx context.Context) (string, bool) {
	userID, ok := ctx.Value(userIDKey{}).(string)
	return userID, ok
}
