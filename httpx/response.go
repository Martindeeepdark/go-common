package httpx

import (
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	gosql "github.com/Martindeeepdark/go-common/database/sql"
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

// Both errorx and standalone go-start applications implement this contract.
// Extra, cause and stack are deliberately outside the HTTP boundary.
type codedError interface {
	error
	Code() int32
	Msg() string
	IsAffectStability() bool
}

type businessError struct {
	Code    int32  `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
	status  int
}

func (e *businessError) Error() string  { return e.Message }
func (e *businessError) GetStatus() int { return e.status }

// FromError converts a service error to a client response. Only explicitly
// public business messages and intentional Huma client errors are forwarded.
func FromError(err error) error {
	if err == nil {
		return nil
	}
	var coded codedError
	if errors.As(err, &coded) {
		return fromCode(coded)
	}
	var status huma.StatusError
	if errors.As(err, &status) {
		if _, converted := status.(*businessError); converted || status.GetStatus() < 500 {
			// Return the original chain to preserve huma.ErrorWithHeaders.
			return err
		}
		safe := huma.NewError(status.GetStatus(), http.StatusText(status.GetStatus()))
		var headers huma.HeadersError
		if errors.As(err, &headers) {
			return huma.ErrorWithHeaders(safe, headers.GetHeaders())
		}
		return safe
	}
	return huma.Error500InternalServerError(http.StatusText(http.StatusInternalServerError))
}

func fromCode(err codedError) error {
	code := err.Code()
	public := !err.IsAffectStability()
	// Preserve the original HTTP status convention for legacy services.
	if code >= 400 && code < 600 {
		message := http.StatusText(int(code))
		if public && code < 500 {
			message = err.Msg()
		}
		return huma.NewError(int(code), message)
	}

	status := http.StatusOK
	switch code {
	case 10002:
		status = http.StatusUnauthorized
	case 10003:
		status = http.StatusForbidden
	case 10004:
		status = http.StatusTooManyRequests
	case 10008:
		status = http.StatusMethodNotAllowed
	case 20001:
		status = http.StatusInternalServerError
	case 20002:
		status = http.StatusServiceUnavailable
	case 20003:
		status = http.StatusNotImplemented
	default:
		if !public && code >= 40000 && code < 50000 {
			return huma.Error400BadRequest(http.StatusText(http.StatusBadRequest))
		}
		if !public || code <= 0 || (code >= 100 && code < 400) {
			return huma.Error500InternalServerError(http.StatusText(http.StatusInternalServerError))
		}
	}
	message := http.StatusText(status)
	if public && status < 500 {
		message = err.Msg()
	}
	return &businessError{Code: code, Message: message, status: status}
}

// A service can return a public business failure alongside a normal JSON
// result. Keep Huma's original success schema and problem+json error model.
func describeBusinessErrors(responses map[string]*huma.Response) {
	const jsonType = "application/json"
	one := float64(1)
	failure := &huma.Schema{
		Type:     "object",
		Required: []string{"code", "message", "data"},
		Properties: map[string]*huma.Schema{
			"code":    {Type: "integer", Minimum: &one},
			"message": {Type: "string"},
			"data":    {Type: "null"},
		},
	}
	if responses["200"] == nil {
		responses["200"] = &huma.Response{
			Description: "Business error",
			Content:     map[string]*huma.MediaType{jsonType: {Schema: failure}},
		}
	} else if media := responses["200"].Content[jsonType]; media != nil && media.Schema != nil {
		media.Schema = &huma.Schema{AnyOf: []*huma.Schema{media.Schema, failure}}
	}
	for status, resp := range responses {
		if resp == nil || (status != "default" && !strings.HasPrefix(status, "4") && !strings.HasPrefix(status, "5")) {
			continue
		}
		if resp.Content["application/problem+json"] != nil && resp.Content[jsonType] == nil {
			resp.Content[jsonType] = &huma.MediaType{Schema: failure}
		}
	}
}
