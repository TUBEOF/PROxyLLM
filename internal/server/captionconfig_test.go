package server

import (
	"context"
	"testing"
	"time"
)

// resolveCaptionConfig handles every knob against live KV settings:
// a "0" disables,
// an absent or invalid value never invents a setting.
func TestResolveCaptionConfig_Knobs(t *testing.T) {
	ctx := context.Background()
	st := openServerStore(t)

	// Absent keys keep the zero values: nothing is invented.
	cfg := resolveCaptionConfig(ctx, st)
	if cfg.Prompt != "" || cfg.Timeout != 0 || cfg.TaskAware != nil || cfg.VisionTool != nil {
		t.Fatalf("absent keys produced settings: %+v", cfg)
	}

	mustSet := func(key, value string) {
		t.Helper()
		if err := st.SetConfigValue(ctx, key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	mustSet(captionPromptKey, "describe the chart")
	mustSet(captionTaskAwareKey, "0")
	mustSet(captionTimeoutMSKey, "2500")
	mustSet(visionToolKey, "0")
	mustSet(visionTemplateKey, "[Bild {n}:]")
	cfg = resolveCaptionConfig(ctx, st)
	if cfg.Prompt != "describe the chart" {
		t.Errorf("prompt = %q", cfg.Prompt)
	}
	if cfg.TaskAware == nil || *cfg.TaskAware != false {
		t.Errorf("task_aware \"0\" must turn the hint off, got %+v", cfg.TaskAware)
	}
	if cfg.Timeout != 2500*time.Millisecond {
		t.Errorf("timeout = %v, want 2500ms", cfg.Timeout)
	}
	if cfg.VisionTool == nil || *cfg.VisionTool != false {
		t.Errorf("vision_tool \"0\" must disable, got %+v", cfg.VisionTool)
	}
	if cfg.VisionPlaceholderTemplate != "[Bild {n}:]" {
		t.Errorf("template = %q", cfg.VisionPlaceholderTemplate)
	}
}

// Values the parser cannot honor keep the default instead of inventing a
// zero or a negative timeout.
func TestResolveCaptionConfig_InvalidKeepsDefaults(t *testing.T) {
	ctx := context.Background()
	st := openServerStore(t)
	if err := st.SetConfigValue(ctx, captionTimeoutMSKey, "not-a-number"); err != nil {
		t.Fatalf("set: %v", err)
	}
	cfg := resolveCaptionConfig(ctx, st)
	if cfg.Timeout != 0 {
		t.Errorf("an invalid timeout value must be ignored, got %v", cfg.Timeout)
	}
}
