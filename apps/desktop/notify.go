package main

import (
	"context"
	"log"
	"strconv"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/dock"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"
)

// nativeAlerts wraps the Wails notification and dock services. They are
// started lazily and not registered as application services, so no Go method
// is bound to any page and a missing bundle identifier (go run) only disables
// notifications instead of failing app startup.
type nativeAlerts struct {
	once     sync.Once
	notes    *notifications.NotificationService
	dock     *dock.DockService
	ok       bool
	asked    bool
	mu       sync.Mutex
	onClick  func()
	badgeVal int
	badgeMu  sync.Mutex
}

func (n *nativeAlerts) init() {
	n.once.Do(func() {
		n.dock = dock.New()
		if err := n.dock.ServiceStartup(context.Background(), application.ServiceOptions{}); err != nil {
			log.Printf("dock: %v", err)
			n.dock = nil
		}
		n.notes = notifications.New()
		if err := n.notes.ServiceStartup(context.Background(), application.ServiceOptions{}); err != nil {
			log.Printf("notifications unavailable: %v", err)
			return
		}
		n.ok = true
		n.notes.OnNotificationResponse(func(notifications.NotificationResult) {
			n.mu.Lock()
			f := n.onClick
			n.mu.Unlock()
			if f != nil {
				go f()
			}
		})
	})
}

func (n *nativeAlerts) notify(id, title, body string) {
	n.init()
	if !n.ok {
		return
	}
	n.mu.Lock()
	ask := !n.asked
	n.asked = true
	n.mu.Unlock()
	if ask {
		if granted, err := n.notes.CheckNotificationAuthorization(); err != nil || !granted {
			if granted, err = n.notes.RequestNotificationAuthorization(); err != nil || !granted {
				log.Printf("notifications not authorized: %v", err)
			}
		}
	}
	if id == "" {
		id = "sous"
	}
	if err := n.notes.SendNotification(notifications.NotificationOptions{ID: id, Title: title, Body: body, ThreadID: "sous"}); err != nil {
		log.Printf("notification: %v", err)
	}
}

func (n *nativeAlerts) badge(count int) {
	n.init()
	if n.dock == nil {
		return
	}
	n.mu.Lock()
	same := n.badgeVal == count
	n.badgeVal = count
	n.mu.Unlock()
	if same {
		return
	}
	// The Wails dock service does dispatch_sync onto the main queue itself, so
	// it must not run on the main thread (InvokeAsync would deadlock and trap).
	go func() {
		n.badgeMu.Lock()
		defer n.badgeMu.Unlock()
		var err error
		switch {
		case count <= 0:
			err = n.dock.RemoveBadge()
		case count > 99:
			err = n.dock.SetBadge("99+")
		default:
			err = n.dock.SetBadge(strconv.Itoa(count))
		}
		if err != nil {
			log.Printf("badge: %v", err)
		}
	}()
}
