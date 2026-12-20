//go:build integration

package openai_test

import (
	"os"
	"testing"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/internal/livetest"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/openai"
)

// newOpenAIReasoningClient is a client on OPENAI_REASONING_MODEL, which must
// be a reasoning model (default gpt-5.4-mini), for tests that set an effort.
// The tests use low because gpt-5.4-mini answers minimal with a 400; the
// adapter still maps minimal 1:1 (ADR-0022).
func newOpenAIReasoningClient(t *testing.T) llms.ChatClient {
	t.Helper()
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("OPENAI_API_KEY not set")
	}
	model := os.Getenv("OPENAI_REASONING_MODEL")
	if model == "" {
		model = "gpt-5.4-mini"
	}
	c, err := openai.New(openai.WithAPIKey(key), openai.WithModel(model))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// ADR-0022: effort maps to reasoning.effort.
func TestIntegrationOpenAIReasoningEffort(t *testing.T) {
	livetest.ReasoningControl(t, newOpenAIReasoningClient(t),
		livetest.Same(llms.ReasoningConfig{Effort: llms.ReasoningEffortLow}),
		livetest.Same(llms.ReasoningConfig{Effort: llms.ReasoningEffortHigh}),
	)
}
