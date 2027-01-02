//go:build trayintegration

package tray

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

// Run under dbus-run-session, with no connection to the desktop bus.
func TestNotifier(t *testing.T) {
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	if r, err := bus.RequestName(watcher, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("need private watcher: %v", err)
	}
	const path = "/StatusNotifierWatcher"
	if _, err := prop.Export(bus, path, prop.Map{watcher: {"IsStatusNotifierHostRegistered": {Value: true}}}); err != nil {
		t.Fatal(err)
	}
	sender := make(chan string, 1)
	err = bus.ExportMethodTable(map[string]any{"RegisterStatusNotifierItem": func(s dbus.Sender, p string) *dbus.Error {
		if p != string(itemPath) {
			return &dbus.ErrMsgInvalidArg
		}
		sender <- string(s)
		return nil
	}}, path, watcher)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("runtime directory bus", func(t *testing.T) {
		// Reuse this test's private bus as a systemd user session socket.
		addr, _, _ := strings.Cut(os.Getenv("DBUS_SESSION_BUS_ADDRESS"), ",")
		path, ok := strings.CutPrefix(addr, "unix:path=")
		if !ok {
			t.Fatal("run with a private filesystem-backed D-Bus session")
		}
		socket, err := dbus.UnescapeBusAddressValue(path)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.Symlink(socket, filepath.Join(dir, "bus")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", dir)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		view, err := newDesktop(menu{connected, []item{open, quit}}, func(item) {})
		if err != nil {
			t.Fatal(err)
		}
		defer view.close()
		<-sender
	})
	click := make(chan item, 2)
	m := menu{connected, []item{open, quit}}
	view, err := newDesktop(m, func(i item) { click <- i })
	if err != nil {
		t.Fatal(err)
	}
	defer view.close()
	service := <-sender
	obj := bus.Object(service, menuPath)
	var rev uint32
	var root layout
	if err := obj.Call(menuInterface+".GetLayout", 0, int32(0), int32(-1), []string{}).Store(&rev, &root); err != nil {
		t.Fatal(err)
	}
	if rev != 1 || len(root.Children) != 3 {
		t.Fatalf("bad layout: %+v", root)
	}
	var row layout
	if err := root.Children[1].Store(&row); err != nil {
		t.Fatal(err)
	}
	send := func() {
		if err := obj.Call(menuInterface+".Event", 0, row.ID, "clicked", dbus.MakeVariant(int32(0)), uint32(0)).Err; err != nil {
			t.Fatal(err)
		}
	}
	send()
	select {
	case action := <-click:
		if action != open {
			t.Fatal(action)
		}
	case <-time.After(time.Second):
		t.Fatal("no menu event")
	}
	m.status = login
	view.update(m)
	if err := obj.Call(menuInterface+".Event", 0, row.ID, "clicked", dbus.MakeVariant(int32(0)), uint32(0)).Err; err == nil {
		t.Fatal("stale ID accepted")
	}
	if len(click) > 0 {
		t.Fatal("stale click")
	}
	var pix []pixmap
	if err := bus.Object(service, itemPath).StoreProperty(sni+".IconPixmap", &pix); err != nil || len(pix) != 1 || len(pix[0].Data) != 4096 {
		t.Fatalf("icon: %v", err)
	}
}
