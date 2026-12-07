package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestCallCapsResponse(t *testing.T) {
	block := make([]byte, 32<<10)
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < maxToolResponseBytes/len(block); i++ {
			if _, err := w.Write(block); err != nil {
				t.Fatalf("有效响应被提前截断: %v", err)
			}
		}
		if n, err := w.Write(block[:1]); n != 0 || !errors.Is(err, errResponseTooLarge) {
			t.Fatalf("超限写入: n=%d, err=%v", n, err)
		}
	})
	out, err := call(context.Background(), api, http.MethodGet, "/v1/models", nil)
	if out != nil || !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("部分响应不应作为结果返回: out=%t, err=%v", out != nil, err)
	}
}
