package webui

import (
	"bytes"
	"testing"

	"github.com/tubeof/proxyllm/internal/reqlog"
	"github.com/tubeof/proxyllm/internal/translate/sse"
)

// The live feed sends one log row as a single named `log` event whose data
// is the row's JSON — a subscriber that misses one event must not lose the
// row's identity fields.
func TestSendLog_OneNamedEventPerRow(t *testing.T) {
	var buf bytes.Buffer
	err := sendLog(sse.NewWriter(&buf), reqlog.LogRow{
		ID: 7, Status: 200, Model: "sim-model", ProviderID: "acc-sim", LatencyMS: 12,
	})
	if err != nil {
		t.Fatalf("sendLog: %v", err)
	}
	out := buf.String()
	if !bytes.Contains([]byte(out), []byte("event: log\ndata: ")) {
		t.Fatalf("wire missing the log event frame: %q", out)
	}
	for _, want := range []string{`"id":7`, `"status":200`, `"model":"sim-model"`} {
		if !bytes.Contains([]byte(out), []byte(want)) {
			t.Errorf("log event data missing %s: %q", want, out)
		}
	}
}
