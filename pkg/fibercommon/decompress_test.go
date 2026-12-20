package fibercommon

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
)

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func zlibBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	_, err := w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func brotliBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriter(&buf)
	_, err := w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

type seen struct {
	called   bool
	body     []byte
	encoding string
	errBody  int
}

// newApp mirrors the services: the middleware first, an error handler that
// logs ctx.Body() (as token-exchange-api's did), and a JSON handler.
func newApp(maxBytes int, s *seen) *fiber.App {
	app := fiber.New(fiber.Config{
		BodyLimit: 1 << 20,
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			s.errBody = len(c.Body())
			return ErrorHandler(c, err)
		},
	})
	app.Use(DecompressionLimit(maxBytes))
	app.Post("/", func(c *fiber.Ctx) error {
		s.called = true
		s.body = append([]byte(nil), c.Body()...)
		s.encoding = c.Get(fiber.HeaderContentEncoding)
		var v map[string]any
		if err := c.BodyParser(&v); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, "bad json")
		}
		return c.JSON(v)
	})
	return app
}

func send(t *testing.T, app *fiber.App, body []byte, encoding string) int {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	if encoding != "" {
		req.Header.Set(fiber.HeaderContentEncoding, encoding)
	}
	resp, err := app.Test(req, -1)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestDecompressionLimitPassesPlainBodies(t *testing.T) {
	s := &seen{}
	require.Equal(t, fiber.StatusOK, send(t, newApp(1024, s), []byte(`{"a":1}`), ""))
	require.True(t, s.called)
	require.JSONEq(t, `{"a":1}`, string(s.body))
}

func TestDecompressionLimitDecodesEachSupportedEncoding(t *testing.T) {
	plain := []byte(`{"hello":"world"}`)
	for name, enc := range map[string][]byte{
		"gzip":     gzipBytes(t, plain),
		"x-gzip":   gzipBytes(t, plain),
		"deflate":  zlibBytes(t, plain),
		"br":       brotliBytes(t, plain),
		"identity": plain,
	} {
		t.Run(name, func(t *testing.T) {
			s := &seen{}
			require.Equal(t, fiber.StatusOK, send(t, newApp(1024, s), enc, name))
			require.Equal(t, plain, s.body)
			require.Empty(t, s.encoding, "the header must be gone so fiber doesn't decode again")
		})
	}
}

func TestDecompressionLimitRefusesABomb(t *testing.T) {
	bomb := gzipBytes(t, make([]byte, 20<<20)) // 20 MiB of zeros, ~20 KiB compressed
	require.Less(t, len(bomb), 1<<20, "fits under BodyLimit, which is the point")
	s := &seen{}
	require.Equal(t, fiber.StatusRequestEntityTooLarge, send(t, newApp(1<<20, s), bomb, "gzip"))
	require.False(t, s.called)
	require.Zero(t, s.errBody, "the error handler must not see (or inflate) the body")
}

func TestDecompressionLimitAcceptsExactlyTheLimit(t *testing.T) {
	body := append([]byte(`{"p":"`), bytes.Repeat([]byte("a"), 100)...)
	body = append(body, []byte(`"}`)...)
	s := &seen{}
	require.Equal(t, fiber.StatusOK, send(t, newApp(len(body), s), gzipBytes(t, body), "gzip"))
	s = &seen{}
	require.Equal(t, fiber.StatusRequestEntityTooLarge, send(t, newApp(len(body)-1, s), gzipBytes(t, body), "gzip"))
}

func TestDecompressionLimitRefusesChainedAndUnknownEncodings(t *testing.T) {
	plain := []byte(`{"a":1}`)
	for _, enc := range []string{"gzip, gzip", "gzip,br", "compress", "zstd"} {
		s := &seen{}
		require.Equal(t, fiber.StatusUnsupportedMediaType, send(t, newApp(1024, s), gzipBytes(t, gzipBytes(t, plain)), enc), enc)
		require.False(t, s.called)
		require.Zero(t, s.errBody)
	}
}

func TestDecompressionLimitRejectsCorruptBodies(t *testing.T) {
	for _, enc := range []string{"gzip", "deflate", "br"} {
		s := &seen{}
		require.Equal(t, fiber.StatusBadRequest, send(t, newApp(1024, s), []byte("definitely not compressed"), enc), enc)
		require.False(t, s.called)
	}
}

func TestDecompressionLimitDefaultsANonPositiveLimit(t *testing.T) {
	s := &seen{}
	big := gzipBytes(t, make([]byte, DefaultMaxDecompressedBodyBytes+1))
	require.Equal(t, fiber.StatusRequestEntityTooLarge, send(t, newApp(0, s), big, "gzip"))
}
