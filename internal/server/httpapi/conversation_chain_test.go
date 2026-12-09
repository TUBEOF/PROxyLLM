// A Responses turn chain (previous_response_id) is ONE conversation: the
// store's RecentConversation window only reuses ids whose conv_key matches,
// and a bare "prv:<response id>" key differs on every turn — the window
// never matches and every turn logs a fresh conversation id. The chained
// turn must derive the PREVIOUS turn's conversation key through the
// response history, so the rolling window applies and all turns share one
// conversation_id.
package httpapi

import (
	"fmt"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func TestResponsesChain_LogsOneConversation(t *testing.T) {
	e := newEnv(t)
	chainResponses(t, e, e.key, 3)

	rows, err := e.store.ListRequestLogsAfter(t.Context(), storage.RequestLogFilter{}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) < 3 {
		t.Fatalf("log rows = %d, want 3", len(rows))
	}
	first := rows[0].ConversationID
	for i, row := range rows[:3] {
		if row.ConversationID == "" {
			t.Fatalf("row %d has no conversation id", i)
		}
		if row.ConversationID != first && i > 0 {
			t.Fatalf("turn %d conversation id = %q, turn 0 = %q (chain split)", i, row.ConversationID, first)
		}
	}
	_ = fmt.Sprint
}
