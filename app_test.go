package main

import (
	"errors"
	"testing"

	"github.com/mozziexwz/node_launcher/internal/winsys"
)

func TestCoreLockRequiredForMaintenanceAndStart(t *testing.T) {
	// Leave ctl nil: the blocked instance must never reach the controller.
	a := &App{lockErr: winsys.ErrAlreadyRunning}
	for name, action := range map[string]func() ([]string, error){
		"start":   a.Start,
		"cleanup": a.Cleanup,
		"fix":     func() ([]string, error) { return a.FixConflict("firewall") },
	} {
		if _, err := action(); !errors.Is(err, errCoreInUse) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
