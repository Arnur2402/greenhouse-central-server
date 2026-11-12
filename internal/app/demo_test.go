package app

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDemoPageServed(t *testing.T) {
	e := newTestEnv(t)
	get := func(path string) (int, string, string) {
		resp, err := http.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(body)
	}
	// корень перенаправляет на /demo/ (клиент следует за редиректом)
	for _, path := range []string{"/", "/demo/"} {
		code, ctype, body := get(path)
		if code != 200 || !strings.HasPrefix(ctype, "text/html") || !strings.Contains(body, "app.js") {
			t.Fatalf("%s: код %d, тип %q", path, code, ctype)
		}
	}
	code, ctype, body := get("/demo/app.js")
	if code != 200 || !strings.Contains(ctype, "javascript") || !strings.Contains(body, "/ws/live") {
		t.Fatalf("app.js: код %d, тип %q", code, ctype)
	}
	if code, _, _ := get("/demo/nope.txt"); code != 404 {
		t.Fatalf("несуществующий файл: код %d", code)
	}
}
