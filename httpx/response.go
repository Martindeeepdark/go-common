package httpx

import (
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	gosql "github.com/Martindeeepdark/go-common/database/sql"
	"github.com/Martindeeepdark/go-common/errorx"
)

// PageBody 统一分页响应结构，与 go-common/database/sql.Pager 对齐并自动生成 OpenAPI Schema。
type PageBody[T any] struct {
	Items []T          `json:"items" doc:"当前页数据列表"`
	Pager *gosql.Pager `json:"pager" doc:"分页元数据"`
}

// NewPageBody 构造非空切片分页体，避免序列化出 null。
func NewPageBody[T any](items []T, pager *gosql.Pager) PageBody[T] {
	if items == nil {
		items = []T{}
	}
	return PageBody[T]{
		Items: items,
		Pager: pager,
	}
}

// FromError 将 go-common/errorx.StatusError 映射为带 HTTP 状态码的标准错误响应。
func FromError(err error) error {
	if err == nil {
		return nil
	}
	var statusErr errorx.StatusError
	if errors.As(err, &statusErr) {
		httpStatus := http.StatusInternalServerError
		code := statusErr.Code()
		switch {
		case code >= 400 && code < 600:
			httpStatus = int(code)
		case code >= 40000 && code < 50000:
			httpStatus = http.StatusBadRequest
		}
		return huma.NewError(httpStatus, statusErr.Msg())
	}
	return huma.Error500InternalServerError(err.Error())
}
