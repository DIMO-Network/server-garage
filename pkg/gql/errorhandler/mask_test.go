package errorhandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/executor"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const secretErrText = "clickhouse: dial tcp 10.0.3.7:9440: auth failed for user lake on s3://secret-bucket"

// schemaFailingWith is a one-field schema whose resolver fails with fail,
// run the way gqlgen's generated code runs a resolver: through the field
// middleware chain, then OperationContext.Error (graphql.AddError per error:
// ErrorOnPath, then the presenter).
func schemaFailingWith(fail error) graphql.ExecutableSchema {
	return &graphql.ExecutableSchemaMock{
		SchemaFunc: func() *ast.Schema {
			return gqlparser.MustLoadSchema(&ast.Source{Name: "t.graphqls", Input: `type Query { hello: String }`})
		},
		ComplexityFunc: func(context.Context, string, string, int, map[string]any) (int, bool) { return 0, false },
		ExecFunc: func(ctx context.Context) graphql.ResponseHandler {
			return func(ctx context.Context) *graphql.Response {
				fc := &graphql.FieldContext{
					Object:     "Query",
					Field:      graphql.CollectedField{Field: &ast.Field{Alias: "hello", Name: "hello"}},
					IsMethod:   true,
					IsResolver: true,
				}
				fctx := graphql.WithFieldContext(ctx, fc)
				opCtx := graphql.GetOperationContext(ctx)
				_, err := opCtx.ResolverMiddleware(fctx, func(context.Context) (any, error) {
					return nil, fail
				})
				if err != nil {
					opCtx.Error(fctx, err) // what generated code's ec.Error does
				}
				return &graphql.Response{Data: []byte(`{"hello":null}`)}
			}
		},
	}
}

// run executes { hello } and returns the errors the caller would receive.
func run(t *testing.T, fail error, mask *MaskRawErrors) gqlerror.List {
	t.Helper()
	exec := executor.New(schemaFailingWith(fail))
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

	// Round-trip through JSON: that is what a client sees.
	body, err := json.Marshal(resp)
	require.NoError(t, err)
	var out struct {
		Errors gqlerror.List `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	require.NotContains(t, string(body), "10.0.3.7")
	return out.Errors
}

// Without MaskRawErrors, ErrorPresenter alone sends the raw text: this is the
// bug MaskRawErrors exists for. If gqlgen ever stops wrapping errors before
// the presenter, this test fails and the docs need revisiting.
func TestErrorPresenterAloneLeaks(t *testing.T) {
	exec := executor.New(schemaFailingWith(errors.New(secretErrText)))
	exec.SetErrorPresenter(ErrorPresenter)
	ctx := graphql.StartOperationTrace(context.Background())
	opCtx, errs := exec.CreateOperationContext(ctx, &graphql.RawParams{Query: `{ hello }`})
	require.Empty(t, errs)
	handler, ctx := exec.DispatchOperation(ctx, opCtx)
	resp := handler(ctx)
	require.Len(t, resp.Errors, 1)
	require.Equal(t, secretErrText, resp.Errors[0].Message)
}

func TestMaskRawErrors_MasksRawError(t *testing.T) {
	errs := run(t, fmt.Errorf("query vehicles: %w", errors.New(secretErrText)), &MaskRawErrors{})
	require.Len(t, errs, 1)
	require.Equal(t, InternalErrorMessage, errs[0].Message)
	require.Equal(t, CodeInternalServerError, errs[0].Extensions["code"])
	require.Equal(t, ast.Path{ast.PathName("hello")}, errs[0].Path)
}

func TestMaskRawErrors_CodedErrorsPassUnchanged(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		err  error
		msg  string
		code string
	}{
		"bad request":  {NewBadRequestError(ctx, errors.New("from must be before to")), "from must be before to", CodeBadRequest},
		"unauthorized": {NewUnauthorizedErrorWithMsg(ctx, errors.New(secretErrText), "unauthorized"), "unauthorized", CodeUnauthorized},
		"not found":    {NewErrorWithMsg(ctx, nil, "vehicle 7 not found", CodeNotFound), "vehicle 7 not found", CodeNotFound},
		// Text wrapped around a gqlerror is dropped: it is the detail being masked.
		"wrapped gqlerror": {fmt.Errorf("db at 10.0.3.7 said: %w", NewBadRequestError(ctx, errors.New("bad interval"))), "bad interval", CodeBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			errs := run(t, tc.err, &MaskRawErrors{})
			require.Len(t, errs, 1)
			require.Equal(t, tc.msg, errs[0].Message)
			require.Equal(t, tc.code, errs[0].Extensions["code"])
		})
	}
}

func TestMaskRawErrors_ListPasses(t *testing.T) {
	ctx := context.Background()
	list := gqlerror.List{
		NewBadRequestError(ctx, errors.New("first")),
		NewBadRequestError(ctx, errors.New("second")),
	}
	errs := run(t, list, &MaskRawErrors{})
	require.Len(t, errs, 2)
	require.Equal(t, "first", errs[0].Message)
	require.Equal(t, "second", errs[1].Message)
}

type denied struct{ privilege string }

func (d denied) Error() string { return "missing privilege " + d.privilege }

func TestMaskRawErrors_PassThrough(t *testing.T) {
	mask := &MaskRawErrors{PassThrough: []PassThroughFunc{nil, PassThroughAs[denied](CodeForbidden)}}

	// The declared type passes, coded, with its own message only.
	errs := run(t, fmt.Errorf("checking 10.0.3.7: %w", denied{"GetLocation"}), mask)
	require.Len(t, errs, 1)
	require.Equal(t, "missing privilege GetLocation", errs[0].Message)
	require.Equal(t, CodeForbidden, errs[0].Extensions["code"])

	// Other raw errors are still masked.
	errs = run(t, errors.New(secretErrText), mask)
	require.Len(t, errs, 1)
	require.Equal(t, InternalErrorMessage, errs[0].Message)
}

func TestMaskRawErrors_MaskNil(t *testing.T) {
	require.NoError(t, MaskRawErrors{}.Mask(context.Background(), nil))
}

// The original error is kept for the logs.
func TestMaskRawErrors_KeepsCause(t *testing.T) {
	cause := errors.New(secretErrText)
	got := MaskRawErrors{}.Mask(context.Background(), cause)
	gqlErr, ok := got.(*gqlerror.Error)
	require.True(t, ok)
	require.ErrorIs(t, gqlErr, cause)
	require.Equal(t, InternalErrorMessage, gqlErr.Message)
}
