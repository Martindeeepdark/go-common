package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	gosql "github.com/Martindeeepdark/go-common/database/sql"
)

type pingInput struct {
	Name string `query:"name" default:"world" doc:"名称"`
}

type pingItem struct {
	Message string `json:"message" doc:"问候语"`
}

type pingOutput struct {
	Body PageBody[pingItem]
}

func TestServerOpenAPIAndHealthz(t *testing.T) {
	srv := New(Config{
		Title:       "Demo API",
		Version:     "1.2.3",
		Description: "单元测试服务",
	})

	Register(srv, huma.Operation{
		OperationID: "list-pings",
		Method:      http.MethodGet,
		Path:        "/api/v1/pings",
		Summary:     "获取问候列表",
		Tags:        []string{"demo"},
	}, func(_ context.Context, input *pingInput) (*pingOutput, error) {
		pager := gosql.NewPager(1, 10)
		pager.SetTotal(1)
		return &pingOutput{
			Body: NewPageBody([]pingItem{{Message: "hello " + input.Name}}, pager),
		}, nil
	})

	// 1. 验证 /healthz
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	// 2. 验证业务接口返回统一分页体
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/pings?name=booster", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var resp PageBody[pingItem]
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Items, 1)
	require.Equal(t, "hello booster", resp.Items[0].Message)
	require.Equal(t, int64(1), resp.Pager.Total)

	// 3. 验证 /openapi.json 自动生成且包含注册路由
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "/api/v1/pings")
	require.Contains(t, rec.Body.String(), "Demo API")

	// 4. 验证 /docs 在线文档页
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	// 5. 验证离线导出 openapi.json 文件
	outPath := filepath.Join(t.TempDir(), "docs", "openapi.json")
	require.NoError(t, srv.WriteOpenAPIFile(outPath))
	raw, err := os.ReadFile(outPath)
	require.NoError(t, err)
	require.Contains(t, string(raw), "list-pings")
}
