// Package tray presents the running session using native desktop menus.
package tray

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/rvyyv-n/taildock/internal/manager"
)

type Options struct {
	Manager *manager.Manager
	Open    func() error
	Quit    func()
}

const (
	connecting   = "Connecting…"
	connected    = "Connected"
	login        = "Sign in required"
	reconnecting = "Reconnecting…"
)

type item struct {
	label, rule string
	checked     bool
}

var open = item{label: "Open dashboard"}
var quit = item{label: "Quit taildock"}

type menu struct {
	status string
	items  []item
}

func snapshot(s manager.StatusSnapshot, rules []manager.RuleSnapshot) menu {
	m := menu{status: connecting, items: []item{open}}
	switch {
	case s.State == "needs_machine_auth":
		m.status = "Waiting for approval"
	case s.State == "needs_login" || s.BackendState == "NeedsLogin":
		m.status = login
	case s.Ready && s.State == "running" && s.Self != nil && s.Self.Online:
		m.status = connected
	case s.Ready:
		m.status = reconnecting
	}
	if s.PAC != nil && (s.PAC.Enabled || s.PAC.Reason == "") {
		label := "Automatic browser routing"
		if s.PAC.RestorePending {
			label = "Retry restoring proxy settings"
		}
		m.items = append(m.items, item{label: label, rule: "pac", checked: s.PAC.Enabled})
	}
	for _, r := range rules {
		if r.Type == manager.RuleProxy && s.PAC != nil && s.PAC.Enabled {
			continue
		}
		label := strings.ToUpper(string(r.Type)) + "   " + r.ListenAddr
		if r.Type == manager.RuleExpose {
			label = "Share   :" + r.RemotePort
		}
		m.items = append(m.items, item{label: label, rule: r.ID, checked: r.State == manager.StateRunning})
	}
	m.items = append(m.items, quit)
	return m
}

type desktop interface {
	update(menu)
	close()
}

func Start(ctx context.Context, opts Options) (func(), error) {
	actions := make(chan item, 8)
	dispatch := func(i item) {
		if i == quit {
			opts.Quit()
			return
		}
		select {
		case actions <- i:
		default:
			log.Print("tray busy")
		}
	}
	current := snapshot(manager.StatusSnapshot{}, nil)
	view, err := newDesktop(current, dispatch)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer view.close()
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		var failedUntil time.Time
		for {
			next := snapshot(opts.Manager.Status(ctx), opts.Manager.ListRules())
			if time.Now().Before(failedUntil) {
				next.status = "Action failed · check dashboard"
			}
			if next.status != current.status || !slices.Equal(next.items, current.items) {
				view.update(next)
				current = next
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case i := <-actions:
				if ctx.Err() != nil {
					return
				}
				var err error
				switch {
				case i == open:
					err = opts.Open()
				case i.rule == "pac":
					err = opts.Manager.SetPAC(!i.checked)
				case i.checked:
					_, err = opts.Manager.StopRule(i.rule)
				default:
					_, err = opts.Manager.StartRule(i.rule)
				}
				failedUntil = time.Time{}
				if err != nil {
					log.Printf("tray action: %v", err)
					failedUntil = time.Now().Add(10 * time.Second)
				}
			}
		}
	}()
	return func() { cancel(); <-done }, nil
}
