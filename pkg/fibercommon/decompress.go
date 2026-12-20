package fibercommon

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/gofiber/fiber/v2"
)

// DefaultMaxDecompressedBodyBytes is the decompressed size cap used by
// DecompressionLimit when it is given a non-positive limit.
const DefaultMaxDecompressedBodyBytes = 10 * 1024 * 1024

// DecompressionLimit returns a middleware that bounds request body
// decompression. Register it first, before anything that reads the body.
//
// Fiber v2's Ctx.Body() (and so BodyParser) inflates the body according to the
// request's Content-Encoding header, up to three chained encodings, with no
// size limit: fiber's BodyLimit only caps the compressed bytes. A few hundred
// bytes of "Content-Encoding: gzip, gzip" become hundreds of MiB in one
// request. This middleware decodes a single gzip, deflate or br encoding itself
// into at most maxBytes, replaces the body with the result and removes the
// header, so nothing downstream decompresses again. It answers 413 when the
// decoded body is larger than maxBytes, 415 for chained or unknown encodings
// and 400 for a corrupt body. Requests without a body encoding pass untouched.
//
// The header is removed before any error is returned, so an error handler that
// reads ctx.Body() can't trigger the unbounded path either.
func DecompressionLimit(maxBytes int) fiber.Handler {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDecompressedBodyBytes
	}
	return func(c *fiber.Ctx) error {
		encoding := strings.ToLower(strings.TrimSpace(c.Get(fiber.HeaderContentEncoding)))
		if encoding == "" || encoding == "identity" {
			if encoding != "" {
				c.Request().Header.Del(fiber.HeaderContentEncoding)
			}
			return c.Next()
		}

		req := c.Request()
		req.Header.Del(fiber.HeaderContentEncoding)
		raw := req.Body()

		decoded, err := decodeBounded(encoding, raw, maxBytes)
		if err != nil {
			req.SetBodyRaw(nil)
			return err
		}
		req.SetBodyRaw(decoded)
		return c.Next()
	}
}

func decodeBounded(encoding string, raw []byte, maxBytes int) ([]byte, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var reader io.Reader
	switch encoding {
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fiber.NewError(fiber.StatusBadRequest, "invalid gzip request body")
		}
		defer zr.Close() //nolint:errcheck // reader over an in-memory buffer
		reader = zr
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fiber.NewError(fiber.StatusBadRequest, "invalid deflate request body")
		}
		defer zr.Close() //nolint:errcheck // reader over an in-memory buffer
		reader = zr
	case "br":
		reader = brotli.NewReader(bytes.NewReader(raw))
	default:
		return nil, fiber.NewError(fiber.StatusUnsupportedMediaType, "unsupported Content-Encoding")
	}

	decoded, err := io.ReadAll(io.LimitReader(reader, int64(maxBytes)+1))
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("invalid %s request body", encoding))
	}
	if len(decoded) > maxBytes {
		return nil, fiber.NewError(fiber.StatusRequestEntityTooLarge, "decompressed request body too large")
	}
	return decoded, nil
}
