package cli

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestUpdateCommandGuards(t *testing.T) {
	t.Setenv("NOVEL_DL_CONTAINER", "1")
	for _, args := range [][]string{{"--compose", "--check"}, {"--compose"}, {}, {"unexpected"}} {
		cmd := newUpdateCmd()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("expected rejection for %v", args)
		}
	}
}

func TestInteractiveUpdateConfirmation(t *testing.T) {
	m := interactiveModel{ctx: context.Background(), state: uiStateInput}
	key := func(k tea.KeyType) tea.Cmd {
		next, cmd := m.Update(tea.KeyMsg{Type: k})
		m = next.(interactiveModel)
		return cmd
	}
	if key(tea.KeyF8) == nil || m.cancelUpdate == nil || key(tea.KeyF8) != nil {
		t.Fatal("expected one check")
	}
	key(tea.KeyEsc)
	next, _ := m.Update(updateResult{message: "1.0.0 → 2.0.0", version: "2.0.0"})
	m = next.(interactiveModel)
	if !strings.Contains(m.status, "F8") || key(tea.KeyEsc) != nil || m.updateOffer != "" {
		t.Fatal("cancel should clear the offer without quitting")
	}
	m.updateOffer = "2.0.0"
	cmd := key(tea.KeyF8)
	if cmd == nil || !strings.Contains(m.status, "安装") {
		t.Fatal("expected confirmation to start install")
	}
	key(tea.KeyEsc)
	if got := cmd().(updateResult); got.message != "已取消更新" || got.version != "" {
		t.Fatalf("unexpected cancellation result %+v", got)
	}
}
