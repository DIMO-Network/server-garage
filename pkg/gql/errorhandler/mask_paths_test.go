package errorhandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/executor"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// itemField is one resolver the test schema runs: a field at path, failing
// the way resolve says.
type itemField struct {
	path    []ast.PathElement
	resolve func(ctx context.Context) (any, error)
}

// fieldContexts nests field contexts for path the way generated code does:
// a name element is a field, an index element a list item.
func fieldContexts(ctx context.Context, path []ast.PathElement) context.Context {
	for _, el := range path {
		switch el := el.(type) {
		case ast.PathName:
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{
				Object:     "Query",
				Field:      graphql.CollectedField{Field: &ast.Field{Alias: string(el), Name: string(el)}},
				IsMethod:   true,
				IsResolver: true,
			})
		case ast.PathIndex:
			idx := int(el)
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Index: &idx, Result: nil})
		}
	}
	return ctx
}

// schemaRunning runs each field as generated code does, panics included:
// the field middleware chain inside a deferred recover that hands the panic
// to OperationContext.Recover, then OperationContext.Error.
func schemaRunning(fields ...itemField) graphql.ExecutableSchema {
	return &graphql.ExecutableSchemaMock{
		SchemaFunc: func() *ast.Schema {
			return gqlparser.MustLoadSchema(&ast.Source{Name: "t.graphqls", Input: `type Query { hello: String }`})
		},
		ComplexityFunc: func(context.Context, string, string, int, map[string]any) (int, bool) { return 0, false },
		ExecFunc: func(ctx context.Context) graphql.ResponseHandler {
			return func(ctx context.Context) *graphql.Response {
				opCtx := graphql.GetOperationContext(ctx)
				for _, f := range fields {
					fctx := fieldContexts(ctx, f.path)
					func() {
						defer func() {
							if r := recover(); r != nil {
								opCtx.Error(fctx, opCtx.Recover(fctx, r))
							}
						}()
						if _, err := opCtx.ResolverMiddleware(fctx, f.resolve); err != nil {
							opCtx.Error(fctx, err)
						}
					}()
				}
				return &graphql.Response{Data: []byte(`{"hello":null}`)}
			}
		},
	}
}

// runFields executes the fields and returns the JSON body a client receives.
func runFields(t *testing.T, mask *MaskRawErrors, fields ...itemField) (string, gqlerror.List) {
	t.Helper()
	exec := executor.New(schemaRunning(fields...))
	if mask != nil {
		exec.Use(*mask)
	}
	exec.SetErrorPresenter(ErrorPresenter)
	ctx := graphql.StartOperationTrace(context.Background())
	opCtx, errs := exec.CreateOperationContext(ctx, &graphql.RawParams{Query: `{ hello }`})
	require.Empty(t, errs)
	handler, ctx := exec.DispatchOperation(ctx, opCtx)
	resp := handler(ctx)
	require.NotNil(t, resp)
	body, err := json.Marshal(resp)
	require.NoError(t, err)
	var out struct {
		Errors gqlerror.List `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return string(body), out.Errors
}

func failing(err error) func(context.Context) (any, error) {
	return func(context.Context) (any, error) { return nil, err }
}

var hello = []ast.PathElement{ast.PathName("hello")}

// silenceStderr hides what graphql.DefaultRecover prints (the panic value and
// a stack) for the length of the test.
func silenceStderr(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, r); close(done) }()
	t.Cleanup(func() {
		os.Stderr = orig
		_ = w.Close()
		<-done
	})
}

// A panic unwinds through MaskRawErrors without being an error return; the
// executor's recover function decides what the caller sees. gqlgen's
// DefaultRecover sends a fixed message, never the panic value.
func TestMaskRawErrors_PanicUsesDefaultRecover(t *testing.T) {
	silenceStderr(t)
	body, errs := runFields(t, &MaskRawErrors{}, itemField{hello, func(context.Context) (any, error) {
		panic(secretErrText)
	}})
	require.Len(t, errs, 1)
	require.Equal(t, "internal system error", errs[0].Message)
	require.Equal(t, ast.Path{ast.PathName("hello")}, errs[0].Path)
	require.NotContains(t, body, "10.0.3.7")
	require.NotContains(t, body, "secret-bucket")
}

// graphql.AddError bypasses MaskRawErrors, and ErrorPresenter cannot mask it
// either (AddError wraps the error in a gqlerror first): its raw text reaches
// the caller. This test documents that; a resolver must only AddError text
// meant for the caller.
func TestMaskRawErrors_AddErrorIsNotMasked(t *testing.T) {
	_, errs := runFields(t, &MaskRawErrors{}, itemField{hello, func(ctx context.Context) (any, error) {
		graphql.AddError(ctx, errors.New(secretErrText))
		return nil, nil
	}})
	require.Len(t, errs, 1)
	require.Equal(t, secretErrText, errs[0].Message, "AddError is documented as not masked")
}

// Each list item's field is masked on its own, at its own path.
func TestMaskRawErrors_ListItems(t *testing.T) {
	ctx := context.Background()
	item := func(i int) []ast.PathElement {
		return []ast.PathElement{ast.PathName("vehicles"), ast.PathIndex(i), ast.PathName("name")}
	}
	body, errs := runFields(t, &MaskRawErrors{},
		itemField{item(0), failing(fmt.Errorf("load: %w", errors.New(secretErrText)))},
		itemField{item(1), failing(NewErrorWithMsg(ctx, nil, "vehicle 2 not found", CodeNotFound))},
		itemField{item(2), func(context.Context) (any, error) { return "ok", nil }},
		itemField{item(3), failing(gqlerror.Wrap(errors.New(secretErrText)))},
	)
	require.NotContains(t, body, "10.0.3.7")
	require.Len(t, errs, 3)
	require.Equal(t, InternalErrorMessage, errs[0].Message)
	require.Equal(t, CodeInternalServerError, errs[0].Extensions["code"])
	require.Equal(t, ast.Path{ast.PathName("vehicles"), ast.PathIndex(0), ast.PathName("name")}, errs[0].Path)
	require.Equal(t, "vehicle 2 not found", errs[1].Message)
	require.Equal(t, CodeNotFound, errs[1].Extensions["code"])
	require.Equal(t, ast.Path{ast.PathName("vehicles"), ast.PathIndex(1), ast.PathName("name")}, errs[1].Path)
	require.Equal(t, InternalErrorMessage, errs[2].Message)
	require.Equal(t, ast.Path{ast.PathName("vehicles"), ast.PathIndex(3), ast.PathName("name")}, errs[2].Path)
}

// An uncoded gqlerror that wraps a raw error carries the raw text as its
// message: gqlerror.Wrap, graphql.ErrorOnPath, and the same inside a list or
// wrapped in more text. Each is masked like the raw error it wraps.
func TestMaskRawErrors_UncodedWrappersAreMasked(t *testing.T) {
	raw := errors.New(secretErrText)
	for name, fail := range map[string]func(ctx context.Context) error{
		"gqlerror.Wrap":       func(context.Context) error { return gqlerror.Wrap(raw) },
		"graphql.ErrorOnPath": func(ctx context.Context) error { return graphql.ErrorOnPath(ctx, raw) },
		"wrapped in text":     func(context.Context) error { return fmt.Errorf("outer: %w", gqlerror.Wrap(raw)) },
		"gqlerror.List":       func(context.Context) error { return gqlerror.List{gqlerror.Wrap(raw)} },
		"list wrapped":        func(context.Context) error { return fmt.Errorf("outer: %w", gqlerror.List{gqlerror.Wrap(raw)}) },
		"uncoded around a raw error with a path": func(ctx context.Context) error {
			return gqlerror.WrapPath(graphql.GetPath(ctx), raw)
		},
	} {
		t.Run(name, func(t *testing.T) {
			body, errs := runFields(t, &MaskRawErrors{}, itemField{hello, func(ctx context.Context) (any, error) { return nil, fail(ctx) }})
			require.NotContains(t, body, "10.0.3.7")
			require.Len(t, errs, 1)
			require.Equal(t, InternalErrorMessage, errs[0].Message)
			require.Equal(t, CodeInternalServerError, errs[0].Extensions["code"])
			require.Equal(t, ast.Path{ast.PathName("hello")}, errs[0].Path)
		})
	}
}

// What a service writes for the caller still passes: coded errors, uncoded
// gqlerrors that wrap nothing (gqlerror.Errorf), an uncoded wrapper around a
// coded gqlerror, and a list mixing them, item by item.
func TestMaskRawErrors_CallerTextPasses(t *testing.T) {
	ctx := context.Background()
	coded := NewBadRequestErrorWithMsg(ctx, errors.New(secretErrText), "bad interval")
	_, errs := runFields(t, &MaskRawErrors{},
		itemField{hello, failing(gqlerror.Errorf("Provide an `id`."))},
		itemField{hello, failing(&gqlerror.Error{Err: coded, Message: coded.Message})},
		itemField{hello, failing(gqlerror.List{
			gqlerror.Errorf("first"),
			gqlerror.Wrap(errors.New(secretErrText)),
			NewUnauthorizedErrorWithMsg(ctx, errors.New(secretErrText), "no token"),
		})},
	)
	require.Len(t, errs, 5)
	require.Equal(t, "Provide an `id`.", errs[0].Message)
	require.Equal(t, "bad interval", errs[1].Message)
	require.Equal(t, CodeBadRequest, errs[1].Extensions["code"])
	require.Equal(t, "first", errs[2].Message)
	require.Equal(t, InternalErrorMessage, errs[3].Message)
	require.Equal(t, "no token", errs[4].Message)
	require.Equal(t, CodeUnauthorized, errs[4].Extensions["code"])
}

// An uncoded wrapper is offered to PassThrough before it is masked.
func TestMaskRawErrors_UncodedWrapperPassThrough(t *testing.T) {
	mask := &MaskRawErrors{PassThrough: []PassThroughFunc{PassThroughAs[denied](CodeForbidden)}}
	_, errs := runFields(t, mask, itemField{hello, failing(gqlerror.Wrap(fmt.Errorf("at 10.0.3.7: %w", denied{"GetVIN"})))})
	require.Len(t, errs, 1)
	require.Equal(t, "missing privilege GetVIN", errs[0].Message)
	require.Equal(t, CodeForbidden, errs[0].Extensions["code"])
	require.Equal(t, http.StatusText(http.StatusForbidden), errs[0].Extensions["reason"])
}

func TestNewErrorWithMsgReasonMatchesCode(t *testing.T) {
	ctx := context.Background()
	for code, reason := range map[string]string{
		CodeUnauthorized:            "Unauthorized",
		CodeForbidden:               "Forbidden",
		CodeNotFound:                "Not Found",
		CodeBadRequest:              "Bad Request",
		CodeBadUserInput:            "Bad Request",
		CodeGraphQLParseFailed:      "Bad Request",
		CodeGraphQLValidationFailed: "Bad Request",
		CodeTooManyRequests:         "Too Many Requests",
		CodeServiceUnavailable:      "Service Unavailable",
		CodeInternalServerError:     "Internal Server Error",
		CodeUnknown:                 "Internal Server Error",
		"SOMETHING_CUSTOM":          "Internal Server Error",
	} {
		t.Run(code, func(t *testing.T) {
			e := NewErrorWithMsg(ctx, nil, "m", code)
			require.Equal(t, reason, e.Extensions["reason"])
			require.Equal(t, code, e.Extensions["code"])
		})
	}
	require.Equal(t, "Unauthorized", NewUnauthorizedError(ctx, errors.New("no token")).Extensions["reason"])
	require.Equal(t, "Bad Request", NewBadRequestError(ctx, errors.New("bad")).Extensions["reason"])
	require.Equal(t, "Internal Server Error", NewInternalErrorWithMsg(ctx, nil, "x").Extensions["reason"])
}
