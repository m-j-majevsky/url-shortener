package grpc

import (
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	"github.com/m-j-majevsky/url-shortener/api"
	"github.com/m-j-majevsky/url-shortener/internal/config"
)

// ServerParams — параметры сборки grpc.Server; заполняется NewServerParams.
type ServerParams struct {
	Handler *ShortenerServer
	// Auth — параметры перехватчика аутентификации; логгер из них
	// используется также перехватчиком логирования.
	Auth AuthParams
}

// NewServerParams формирует ServerParams из конфигурации, gRPC-хендлера,
// сервиса и логгера (зеркально handler.NewRouterParams).
func NewServerParams(cfg config.ApplicationConfig, handler *ShortenerServer, users UserRegistrator, log *zap.Logger) ServerParams {
	return ServerParams{
		Handler: handler,
		Auth:    NewAuthParams(cfg, users, log),
	}
}

// NewServer собирает grpc.Server: цепочка unary-перехватчиков (логирование,
// затем аутентификация — аналог последовательности logger.WithLogging и
// CookieMiddleware в роутере), регистрация ShortenerServiceServer и
// reflection (включён безоговорочно как стандартная dev-практика для ручных
// проверок grpcurl и отладки). Дополнительные опции (TLS — grpc.Creds)
// передаёт cmd/shortener/main.go через opts.
func NewServer(params ServerParams, opts ...grpc.ServerOption) *grpc.Server {
	log := params.Auth.Logger
	if log == nil {
		log = zap.NewNop()
	}

	opts = append(opts,
		grpc.ChainUnaryInterceptor(
			unaryLoggingInterceptor(log),
			unaryAuthInterceptor(params.Auth),
		),
	)

	srv := grpc.NewServer(opts...)

	api.RegisterShortenerServiceServer(srv, params.Handler)
	reflection.Register(srv)

	return srv
}
