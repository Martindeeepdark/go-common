package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
)

// Config 定义 HTTP 服务与 OpenAPI 文档基础配置。
type Config struct {
	Title       string
	Version     string
	Description string
	Addr        string
	OpenAPIPath string // 默认 "/openapi"（自动提供 /openapi.json 与 /openapi.yaml）
	DocsPath    string // 默认 "/docs"
}

// Server 封装标准库 ServeMux 与 Huma OpenAPI 3.1 引擎。
type Server struct {
	mux    *http.ServeMux
	api    huma.API
	server *http.Server
}

// New 构造带自动 OpenAPI 3.1 与 /healthz 的 HTTP 服务底座。
func New(cfg Config) *Server {
	if cfg.Title == "" {
		cfg.Title = "Go Service API"
	}
	if cfg.Version == "" {
		cfg.Version = "1.0.0"
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}

	mux := http.NewServeMux()
	humaCfg := huma.DefaultConfig(cfg.Title, cfg.Version)
	humaCfg.Info.Description = cfg.Description
	if cfg.OpenAPIPath != "" {
		humaCfg.OpenAPIPath = cfg.OpenAPIPath
	}
	if cfg.DocsPath != "" {
		humaCfg.DocsPath = cfg.DocsPath
	}

	api := humago.New(mux, humaCfg)

	s := &Server{
		mux: mux,
		api: api,
		server: &http.Server{
			Addr:              cfg.Addr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		},
	}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	return s
}

// Register 注册一个类型安全的接口，自动校验请求、生成 OpenAPI 并通过 FromError 处理业务错误。
func Register[I, O any](s *Server, op huma.Operation, handler func(context.Context, *I) (*O, error)) {
	// Huma populates the response map during registration. Extend only its
	// inferred contract, leaving explicitly supplied response schemas alone.
	inferred := op.Responses == nil
	if inferred {
		op.Responses = map[string]*huma.Response{}
	}
	huma.Register(s.api, op, func(ctx context.Context, input *I) (*O, error) {
		output, err := handler(ctx, input)
		if err != nil {
			return nil, FromError(err)
		}
		return output, nil
	})
	if inferred && !op.Hidden {
		describeBusinessErrors(op.Responses)
	}
}

// API 返回底层 Huma API 实例。
func (s *Server) API() huma.API {
	return s.api
}

// Mux 返回底层标准库 ServeMux，兼容原生 http.Handler。
func (s *Server) Mux() *http.ServeMux {
	return s.mux
}

// Handler 返回可直接用于 httptest 或外层中间件包装的 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.server.Handler
}

// Use 追加外层 HTTP 中间件。
func (s *Server) Use(mws ...func(http.Handler) http.Handler) {
	h := s.server.Handler
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	s.server.Handler = h
}

// OpenAPIJSON 离线序列化当前全部已注册接口的 OpenAPI 3.1 JSON。
func (s *Server) OpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(s.api.OpenAPI(), "", "  ")
}

// WriteOpenAPIFile 将当前 OpenAPI 3.1 文档写入指定文件（供前端生成 TS 类型与 CI 漂移校验）。
func (s *Server) WriteOpenAPIFile(path string) error {
	data, err := s.OpenAPIJSON()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// Start 启动 HTTP 服务并监听 SIGINT/SIGTERM 优雅停机。
func (s *Server) Start() error {
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		if err := s.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-quit:
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.server.Shutdown(ctx)
	}
}
