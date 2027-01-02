package tray

import (
	"bytes"
	"testing"

	"github.com/rvyyv-n/taildock/internal/manager"
)

func TestMenu(t *testing.T) {
	for _, tc := range []struct {
		state manager.StatusSnapshot
		want  string
	}{
		{manager.StatusSnapshot{}, connecting},
		{manager.StatusSnapshot{State: "needs_login", AuthURL: "secret"}, login},
		{manager.StatusSnapshot{Ready: true, State: "running", Self: &manager.SelfSnapshot{}}, reconnecting},
		{manager.StatusSnapshot{Ready: true, State: "running", Self: &manager.SelfSnapshot{Online: true}}, connected},
	} {
		m := snapshot(tc.state, []manager.RuleSnapshot{
			{ID: "t3", Type: manager.RuleProxy, ListenAddr: "127.0.0.1:1055", ProxyUser: "secret", State: manager.StateRunning},
			{ID: "t7", Type: manager.RuleExpose, RemotePort: "443", Target: "secret"},
		})
		if m.status != tc.want || len(m.items) != 4 || m.items[0] != open || m.items[3] != quit ||
			m.items[1] != (item{"PROXY   127.0.0.1:1055", "t3", true}) || m.items[2] != (item{"Share   :443", "t7", false}) {
			t.Fatalf("unexpected menu %+v", m)
		}
	}
	if len(icon(connected)) != 32*32*4 || bytes.Equal(icon(connected), icon(login)) {
		t.Fatal("missing status icon")
	}
}

func TestRoutingMenu(t *testing.T) {
	s := manager.StatusSnapshot{Ready: true, PAC: &manager.PACStatus{Enabled: true}}
	m := snapshot(s, []manager.RuleSnapshot{{ID: "t1", Type: manager.RuleProxy, State: manager.StateRunning}})
	if len(m.items) != 3 || m.items[1].rule != "pac" || !m.items[1].checked {
		t.Fatalf("active menu: %+v", m)
	}
	s.PAC = &manager.PACStatus{Reason: "ineligible proxy"}
	if len(snapshot(s, nil).items) != 2 {
		t.Fatal("offered unusable toggle")
	}
}
