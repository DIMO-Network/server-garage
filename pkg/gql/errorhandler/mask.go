package errorhandler

import (
	"context"
	"errors"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// InternalErrorMessage is the message a masked error reaches the caller with.
const InternalErrorMessage = "internal server error"

// PassThroughFunc decides whether a resolver error that is not a gqlerror is
// meant for the caller. It returns the coded error to send instead, or false
// to let MaskRawErrors mask it.
type PassThroughFunc func(ctx context.Context, err error) (*gqlerror.Error, bool)

// PassThroughAs passes through any error whose chain holds a T, coded with
// code and carrying T's own message (not the text wrapped around it). Use it
// for a service's own caller-facing error types, for example
//
//	errorhandler.PassThroughAs[auth.UnauthorizedError](errorhandler.CodeUnauthorized)
func PassThroughAs[T error](code string) PassThroughFunc {
	return func(ctx context.Context, err error) (*gqlerror.Error, bool) {
		var target T
		if !errors.As(err, &target) {
			return nil, false
		}
		return NewErrorWithMsg(ctx, target, target.Error(), code), true
	}
}

// MaskRawErrors is a gqlgen handler extension that keeps raw resolver and
// directive errors (SQL, driver, upstream and hostname text) away from
// callers. Install it with ErrorPresenter on every GraphQL entry point:
//
//	srv.Use(errorhandler.MaskRawErrors{})
//	srv.SetErrorPresenter(errorhandler.ErrorPresenter)
//
// ErrorPresenter alone does not mask: gqlgen wraps every resolver error in a
// *gqlerror.Error (graphql.AddError → gqlerror.ErrorOnPath) before the
// presenter sees it, so the presenter cannot tell a raw error from a coded one.
// MaskRawErrors runs earlier, on the error the resolver returned.
//
// What reaches the caller unchanged:
//   - a *gqlerror.Error or gqlerror.List anywhere in the chain, such as the
//     NewXxxError constructors in this package or gqlerror.Errorf. A gqlerror
//     wrapped in more text (fmt.Errorf("...: %w", gqlErr)) passes as the
//     inner gqlerror only, since the outer text is the kind of detail being
//     masked. A gqlerror.List is checked item by item.
//   - errors a PassThrough function claims, coded as it says.
//
// A gqlerror with no "code" extension that wraps another error
// (gqlerror.Wrap(err), graphql.ErrorOnPath(ctx, err)) carries that error's
// raw text as its message, so it is treated as the error it wraps: offered to
// PassThrough, else masked.
//
// Everything else becomes a coded INTERNAL_SERVER_ERROR with the message
// "internal server error". The original error stays in the gqlerror's Err,
// which ErrorPresenter logs.
//
// Not covered: argument coercion runs before field middleware, so input
// errors keep their messages. Errors a resolver adds with graphql.AddError
// instead of returning do not pass through MaskRawErrors and are sent as they
// are. A panic is not an error return either: gqlgen's recover function turns
// it into the caller's error (graphql.DefaultRecover sends "internal system
// error"). And a message built from raw text (gqlerror.Errorf("...: %v", err))
// is the caller's own text to MaskRawErrors and passes.
type MaskRawErrors struct {
	// PassThrough lists the service's own caller-facing error types that are
	// not gqlerrors. The first function that claims an error decides its code.
	PassThrough []PassThroughFunc
}

var _ interface {
	graphql.HandlerExtension
	graphql.FieldInterceptor
} = MaskRawErrors{}

// ExtensionName implements graphql.HandlerExtension.
func (MaskRawErrors) ExtensionName() string { return "MaskRawErrors" }

// Validate implements graphql.HandlerExtension.
func (MaskRawErrors) Validate(graphql.ExecutableSchema) error { return nil }

// InterceptField implements graphql.FieldInterceptor.
func (m MaskRawErrors) InterceptField(ctx context.Context, next graphql.Resolver) (any, error) {
	res, err := next(ctx)
	if err == nil {
		return res, nil
	}
	return res, m.Mask(ctx, err)
}

// Mask returns the error a caller may see for err: the gqlerror inside it,
// the coded error a PassThrough function gives, or a coded internal server
// error that keeps err for logging. It is exported for entry points that do
// not run gqlgen field middleware.
func (m MaskRawErrors) Mask(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	// The inner error each time, never err itself: text wrapped around it is
	// what is being masked.
	var list gqlerror.List
	if errors.As(err, &list) {
		out := make(gqlerror.List, 0, len(list))
		for _, e := range list {
			if e != nil {
				out = append(out, m.maskGQLError(ctx, e))
			}
		}
		return out
	}
	var gqlErr *gqlerror.Error
	if errors.As(err, &gqlErr) {
		return m.maskGQLError(ctx, gqlErr)
	}
	return m.maskRaw(ctx, err)
}

// maskGQLError passes gqlErr unless it is an uncoded wrapper of another error,
// whose message is that error's raw text; that one is masked as the error it
// wraps, keeping its path.
func (m MaskRawErrors) maskGQLError(ctx context.Context, gqlErr *gqlerror.Error) *gqlerror.Error {
	if gqlErr.Err == nil || ErrCode(gqlErr) != "" {
		return gqlErr
	}
	var inner *gqlerror.Error
	if errors.As(gqlErr.Err, &inner) {
		return m.maskGQLError(ctx, inner)
	}
	masked := m.maskRaw(ctx, gqlErr.Err)
	if len(gqlErr.Path) > 0 {
		masked.Path = gqlErr.Path
	}
	return masked
}

// maskRaw is the coded error a PassThrough function gives for err, or a coded
// internal server error that keeps err for logging.
func (m MaskRawErrors) maskRaw(ctx context.Context, err error) *gqlerror.Error {
	for _, pass := range m.PassThrough {
		if pass == nil {
			continue
		}
		if coded, ok := pass(ctx, err); ok && coded != nil {
			return coded
		}
	}
	return NewInternalErrorWithMsg(ctx, err, InternalErrorMessage)
}
