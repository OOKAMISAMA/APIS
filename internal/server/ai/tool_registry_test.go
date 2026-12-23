package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/wire"
)

type stubTool struct {
	name string
	desc string
	exec func(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error)
}

func (s *stubTool) Name() string { return s.name }
func (s *stubTool) Definition() wire.ToolDefinition {
	return wire.ToolDefinition{
		Name:        s.name,
		Description: s.desc,
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}
func (s *stubTool) Execute(ctx context.Context, call ToolCallContext) (ToolExecutionOutcome, error) {
	if s.exec != nil {
		return s.exec(ctx, call)
	}
	return ToolExecutionOutcome{Text: "ok:" + s.name}, nil
}

func TestToolRegistryDeterministicASCIISorting(t *testing.T) {
	names := []string{"zeta_tool", "alpha_tool", "Beta_tool", "execute_command", "a_tool"}
	wantOrder := []string{"Beta_tool", "a_tool", "alpha_tool", "execute_command", "zeta_tool"}

	reg, err := NewToolRegistry()
	if err != nil {
		t.Fatalf("NewToolRegistry: %v", err)
	}
	for _, n := range names {
		if err := reg.Register(&stubTool{name: n, desc: "desc-" + n}); err != nil {
			t.Fatalf("Register %q: %v", n, err)
		}
	}

	// Verify deterministic ASCII order across repeated calls.
	var firstBytes []byte
	for i := 0; i < 50; i++ {
		defs := reg.Definitions()
		gotNames := reg.Names()
		if len(defs) != len(wantOrder) || len(gotNames) != len(wantOrder) {
			t.Fatalf("len mismatch: defs=%d names=%d want=%d", len(defs), len(gotNames), len(wantOrder))
		}
		for idx, want := range wantOrder {
			if defs[idx].Name != want {
				t.Fatalf("iter %d defs[%d].Name = %q, want %q", i, idx, defs[idx].Name, want)
			}
			if gotNames[idx] != want {
				t.Fatalf("iter %d names[%d] = %q, want %q", i, idx, gotNames[idx], want)
			}
		}
		raw, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("marshal defs: %v", err)
		}
		if firstBytes == nil {
			firstBytes = raw
		} else if !bytes.Equal(firstBytes, raw) {
			t.Fatalf("non-deterministic Definitions serialization on iter %d", i)
		}
	}
}

func TestToolRegistryValidationAndConcurrency(t *testing.T) {
	reg, err := NewToolRegistry()
	if err != nil {
		t.Fatalf("NewToolRegistry: %v", err)
	}

	if err := reg.Register(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("register nil err = %v, want ErrInvalidConfig", err)
	}
	if err := reg.Register(&stubTool{name: "   "}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("register empty name err = %v, want ErrInvalidConfig", err)
	}
	if err := reg.Register(&stubTool{name: "dup_tool"}); err != nil {
		t.Fatalf("first register failed: %v", err)
	}
	if err := reg.Register(&stubTool{name: "dup_tool"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("duplicate register err = %v, want ErrInvalidConfig", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			_ = reg.Register(&stubTool{name: fmt.Sprintf("tool_%02d", id)})
		}(i)
		go func() {
			defer wg.Done()
			_ = reg.Definitions()
			_, _ = reg.Lookup("dup_tool")
			_ = reg.Names()
		}()
	}
	wg.Wait()
}
