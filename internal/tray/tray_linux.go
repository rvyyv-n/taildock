package tray

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"

	"github.com/rvyyv-n/taildock/internal/sessionbus"
)

const (
	sni                           = "org.kde.StatusNotifierItem"
	watcher                       = "org.kde.StatusNotifierWatcher"
	menuInterface                 = "com.canonical.dbusmenu"
	itemPath      dbus.ObjectPath = "/StatusNotifierItem"
	menuPath      dbus.ObjectPath = "/Menu"
)

type pixmap struct {
	Width, Height int32
	Data          []byte
}
type layout struct {
	ID         int32
	Properties map[string]dbus.Variant
	Children   []dbus.Variant
}

type notifier struct {
	conn     *dbus.Conn
	props    *prop.Properties
	dispatch func(item)
	mu       sync.RWMutex
	revision uint32
	root     layout
	actions  map[int32]item
	nextID   int32
}

func newDesktop(m menu, dispatch func(item)) (desktop, error) {
	addr := sessionbus.Address(os.Getenv)
	if addr == "" {
		return nil, errors.New("no desktop session bus")
	}
	conn, err := dbus.Connect(addr)
	if err != nil {
		return nil, err
	}
	n := &notifier{conn: conn, dispatch: dispatch}
	if err = n.register(m); err != nil {
		n.close()
		return nil, err
	}
	return n, nil
}

func (n *notifier) register(m menu) error {
	activate := func(int32, int32) *dbus.Error { n.dispatch(open); return nil }
	if err := n.conn.ExportMethodTable(map[string]any{"Activate": activate, "SecondaryActivate": activate}, itemPath, sni); err != nil {
		return err
	}
	if err := n.conn.Export(n, menuPath, menuInterface); err != nil {
		return err
	}
	var err error
	n.props, err = prop.Export(n.conn, itemPath, prop.Map{sni: {
		"Category": {Value: "ApplicationStatus"}, "Id": {Value: "taildock"}, "Title": {Value: "taildock"},
		"Status": {Value: "Active"}, "WindowId": {Value: uint32(0)}, "Menu": {Value: menuPath},
		"ItemIsMenu": {Value: false}, "IconName": {Value: ""}, "IconPixmap": {Value: []pixmap{}},
	}})
	if err != nil {
		return err
	}
	if _, err = prop.Export(n.conn, menuPath, prop.Map{menuInterface: {
		"Version": {Value: uint32(3)}, "TextDirection": {Value: "ltr"}, "Status": {Value: "normal"}, "IconThemePath": {Value: []string{}},
	}}); err != nil {
		return err
	}
	n.update(m)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	obj := n.conn.Object(watcher, "/StatusNotifierWatcher")
	var host bool
	if err = obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, watcher, "IsStatusNotifierHostRegistered").Store(&host); err != nil {
		return err
	}
	if !host {
		return errors.New("no StatusNotifier host")
	}
	return obj.CallWithContext(ctx, watcher+".RegisterStatusNotifierItem", 0, string(itemPath)).Err
}

func (n *notifier) close() { _ = n.conn.Close() }
func (n *notifier) update(m menu) {
	n.mu.Lock()
	n.revision++
	rev := n.revision
	n.actions = make(map[int32]item)
	n.root = layout{Properties: map[string]dbus.Variant{"children-display": dbus.MakeVariant("submenu")}}
	// Never reuse a deleted row's ID for a different action on a stale menu.
	for _, i := range append([]item{{label: "taildock · " + m.status}}, m.items...) {
		n.nextID++
		props := map[string]dbus.Variant{"label": dbus.MakeVariant(i.label)}
		if i.rule != "" {
			props["toggle-type"] = dbus.MakeVariant("checkmark")
			var checked int32
			if i.checked {
				checked = 1
			}
			props["toggle-state"] = dbus.MakeVariant(checked)
		}
		if len(n.root.Children) == 0 {
			props["enabled"] = dbus.MakeVariant(false)
		} else {
			n.actions[n.nextID] = i
		}
		n.root.Children = append(n.root.Children, dbus.MakeVariant(layout{ID: n.nextID, Properties: props}))
	}
	n.mu.Unlock()
	n.props.SetMust(sni, "Title", "taildock · "+m.status)
	n.props.SetMust(sni, "IconPixmap", []pixmap{{32, 32, icon(m.status)}})
	_ = n.conn.Emit(itemPath, sni+".NewIcon")
	_ = n.conn.Emit(itemPath, sni+".NewTitle")
	_ = n.conn.Emit(menuPath, menuInterface+".LayoutUpdated", rev, int32(0))
}

func (n *notifier) GetLayout(parent, depth int32, _ []string) (uint32, layout, *dbus.Error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if parent != 0 {
		for _, child := range n.root.Children {
			row := child.Value().(layout)
			if row.ID == parent {
				return n.revision, row, nil
			}
		}
		return 0, layout{}, &dbus.ErrMsgInvalidArg
	}
	root := n.root
	if depth == 0 {
		root.Children = nil
	}
	return n.revision, root, nil
}
func (n *notifier) AboutToShow(int32) (bool, *dbus.Error) { return false, nil }
func (n *notifier) Event(id int32, event string, _ dbus.Variant, _ uint32) *dbus.Error {
	n.mu.RLock()
	action, ok := n.actions[id]
	n.mu.RUnlock()
	if !ok {
		return &dbus.ErrMsgInvalidArg
	}
	if event == "clicked" {
		n.dispatch(action)
	}
	return nil
}

type menuProperties struct {
	ID         int32
	Properties map[string]dbus.Variant
}

func (n *notifier) GetGroupProperties(ids []int32, _ []string) ([]menuProperties, *dbus.Error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	var rows []menuProperties
	for _, v := range n.root.Children {
		row := v.Value().(layout)
		if len(ids) == 0 || slices.Contains(ids, row.ID) {
			rows = append(rows, menuProperties{row.ID, row.Properties})
		}
	}
	return rows, nil
}

type menuEvent struct {
	ID   int32
	Name string
	Data dbus.Variant
	Time uint32
}

func (n *notifier) EventGroup(events []menuEvent) ([]int32, *dbus.Error) {
	var failed []int32
	for _, e := range events {
		if err := n.Event(e.ID, e.Name, e.Data, e.Time); err != nil {
			failed = append(failed, e.ID)
		}
	}
	return failed, nil
}
