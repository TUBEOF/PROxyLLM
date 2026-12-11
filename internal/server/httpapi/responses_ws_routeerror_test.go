package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tubeof/proxyllm/internal/storage"
)

// writeRouteErrorWS: a request the pipeline cannot route ends the WebSocket
// stream with an error frame naming the reason, and the request row carries
// the mapRouteError status — a WS client is never left hanging without an
// answer.
func TestResponsesWebSocket_RouteErrorFrame(t *testing.T) {
	e := newEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.key}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// A model no rule can route.
	if err := conn.Write(ctx, websocket.MessageText, []byte(
		`{"type":"response.create","model":"no-such-model-anywhere","input":"Hello"}`)); err != nil {
		t.Fatalf("write create: %v", err)
	}
	var sawError bool
	var code, message string
	for !sawError {
		_, data, rerr := conn.Read(ctx)
		if rerr != nil {
			break
		}
		var ev map[string]any
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		if ev["type"] == "error" || ev["code"] != nil {
			sawError = true
			code, _ = ev["code"].(string)
			message, _ = ev["message"].(string)
		}
	}
	if !sawError {
		t.Fatal("no error frame for the unroutable model")
	}
	if code == "" || message == "" {
		t.Errorf("error frame incomplete: code=%q message=%q", code, message)
	}

	// The row write is detached from the request: give it its moment.
	deadline := time.Now().Add(3 * time.Second)
	var logs []storage.RequestLog
	for time.Now().Before(deadline) {
		logs = e.requestLogs(t)
		if len(logs) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	if logs[0].Status != http.StatusNotFound {
		t.Errorf("row status = %d, want 404 (mapRouteError for a unroutable model)", logs[0].Status)
	}
}
