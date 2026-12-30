package httpx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"github.com/Martindeeepdark/go-common/errorx"
)

// Exercise the real adapter. Huma serializes arbitrary errors differently from
// StatusError, so checking err.Error alone would miss leaked causes.
func TestHandlerErrors(t *testing.T) {
	const private = "private store failure"
	cause := errors.New(private)
	errorx.Register(1001002, "user {id} disabled", errorx.WithAffectStability(false))
	errorx.Register(1001003, private)
	business := errorx.WrapByCode(cause, 1001002, errorx.KV("id", "42"), errorx.Extra("detail", private))
	wrapped := fmt.Errorf("private wrapper: %w", business)
	for _, tc := range []struct {
		name   string
		err    error
		status int
		want   string
	}{
		{"raw", cause, 500, ""},
		{"explicit conversion", FromError(cause), 500, ""},
		{"internal", errorx.New(1001003), 500, ""},
		{"unknown", errorx.New(1234567), 500, ""},
		{"business", wrapped, 200, `{"code":1001002,"message":"user 42 disabled","data":null}`},
		{"converted business", FromError(wrapped), 200, `{"code":1001002,"message":"user 42 disabled","data":null}`},
		{"converted unavailable", FromError(errorx.New(20002)), 503, `{"code":20002,"message":"Service Unavailable","data":null}`},
		{"explicit Huma 5xx", huma.ErrorWithHeaders(huma.Error503ServiceUnavailable(private, cause), http.Header{"Retry-After": {"5"}}), 503, ""},
		{"explicit Huma", huma.ErrorWithHeaders(huma.Error409Conflict("conflict"), http.Header{"Retry-After": {"5"}}), 409, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Config{})
			Register(srv, huma.Operation{OperationID: "fail", Method: "POST", Path: "/fail"},
				func(context.Context, *struct{}) (*pingOutput, error) {
					return &pingOutput{Body: NewPageBody([]pingItem{{Message: private}}, nil)}, tc.err
				})
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/fail", nil))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "private")
			require.NotContains(t, rec.Body.String(), "stack=")
			if tc.want != "" {
				require.JSONEq(t, tc.want, rec.Body.String())
			}
			if tc.status == 409 || tc.name == "explicit Huma 5xx" {
				require.Equal(t, "5", rec.Header().Get("Retry-After"))
			}
			if tc.status == 409 {
				require.Contains(t, rec.Body.String(), "conflict")
			}
		})
	}
}

func TestFromErrorStatus(t *testing.T) {
	require.Nil(t, FromError(nil))
	for _, tc := range []struct {
		code   int32
		status int
	}{
		{400, 400}, {404, 404}, {503, 503}, {40001, 400},
		{10002, 401}, {10003, 403}, {10004, 429}, {10008, 405},
		{20001, 500}, {20002, 503}, {20003, 501},
	} {
		errorx.Register(tc.code, "private")
		var e huma.StatusError
		require.ErrorAs(t, FromError(errorx.New(tc.code)), &e)
		require.Equal(t, tc.status, e.GetStatus(), "code %d", tc.code)
		require.NotContains(t, e.Error(), "private")
	}
}

// go-start can generate standalone errors without a dependency on errorx.
type localError struct{}

func (localError) Error() string           { return "private" }
func (localError) Code() int32             { return 40042 }
func (localError) Msg() string             { return "order closed" }
func (localError) IsAffectStability() bool { return false }

func TestPublicCodeAndRouteMiss(t *testing.T) {
	var status huma.StatusError
	require.ErrorAs(t, FromError(localError{}), &status)
	require.Equal(t, 200, status.GetStatus())
	require.Equal(t, "order closed", status.Error())

	rec := httptest.NewRecorder()
	New(Config{}).Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/absent", nil))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, "404 page not found\n", rec.Body.String())
}

func TestBusinessErrorOpenAPI(t *testing.T) {
	srv := New(Config{})
	handle := func(context.Context, *struct{}) (*pingOutput, error) { return nil, localError{} }
	Register(srv, huma.Operation{OperationID: "query", Method: "POST", Path: "/query"}, handle)
	responses := srv.API().OpenAPI().Paths["/query"].Post.Responses
	choices := responses["200"].Content["application/json"].Schema.AnyOf
	require.Len(t, choices, 2)
	require.NotEmpty(t, choices[0].Ref)
	require.Equal(t, "null", choices[1].Properties["data"].Type)
	require.NotNil(t, responses["default"].Content["application/problem+json"])
	require.Same(t, choices[1], responses["default"].Content["application/json"].Schema)

	custom := &huma.Schema{Type: "string"}
	Register(srv, huma.Operation{OperationID: "custom", Method: "POST", Path: "/custom", Responses: map[string]*huma.Response{
		"200": {Content: map[string]*huma.MediaType{"application/json": {Schema: custom}}},
	}}, handle)
	require.Same(t, custom, srv.API().OpenAPI().Paths["/custom"].Post.Responses["200"].Content["application/json"].Schema)
	b, err := srv.OpenAPIJSON()
	require.NoError(t, err)
	require.Contains(t, string(b), `"anyOf"`)
}
