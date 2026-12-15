// RequiredCapabilities sees every image in the request: ImageRefs() walks
// tool-result content on purpose (ir/images.go does its replacement walk the
// same way), and a nested image is exactly the modality a capability gap
// would be learned from. A nested-only image request must therefore need
// vision, or it dispatches to a blind model with no caption rescue.
package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestRequiredCapabilities_ImageInsideToolResult(t *testing.T) {
	req := ir.Request{Messages: []ir.Message{{
		Role: ir.RoleUser,
		Parts: []ir.Part{
			ir.ToolResultPart{ToolUseID: "toolu_1", Content: []ir.Part{
				ir.ImagePart{Source: "base64", MediaType: "image/png", Data: "AAAA"},
			}},
		},
	}}}
	if len(req.ImageRefs()) != 1 {
		t.Fatalf("ImageRefs = %d, want 1", len(req.ImageRefs()))
	}
	if !routing.RequiredCapabilities(req).Vision {
		t.Fatalf("nested-only image request routed without a vision requirement: caps = %+v (tools %s)",
			routing.RequiredCapabilities(req), json.RawMessage(``))
	}
}
