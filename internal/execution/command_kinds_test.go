package execution

import (
	"testing"
)

func TestUnknownCommandKindsRemainUnacked(t *testing.T) {
	e, acks := commandExecutor(t, []command{{ID: "unknown", Kind: "future_kind"}}, false)
	if err := e.pollCommands(t.Context()); err != nil {
		t.Fatal(err)
	}
	if *acks != 0 {
		t.Fatal("unknown kind acked")
	}
}
