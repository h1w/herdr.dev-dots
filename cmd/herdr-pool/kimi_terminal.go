package main

import (
	"errors"
	"io"
	"time"
)

// Kimi Code publishes its own status. Wait for the first root idle report
// before pasting into its interactive composer. This can follow a trust
// prompt, so the startup timeout only applies while the TUI is loading.
type kimiTerminal struct {
	task    string
	ready   chan struct{}
	blocked chan struct{}
	status  osc7501StartupFilter
}

func newKimiTerminal(task string) (*kimiTerminal, error) {
	task, err := normalizeTerminalTask(task)
	if err != nil {
		return nil, err
	}
	k := &kimiTerminal{task: task, ready: make(chan struct{}), blocked: make(chan struct{}, 1)}
	k.status = osc7501StartupFilter{dst: io.Discard, onState: func(state string, _ []byte) bool {
		switch state {
		case "blocked":
			select {
			case k.blocked <- struct{}{}:
			default:
			}
		case "idle":
			close(k.ready)
			k.status.onState = nil
		}
		return false
	}}
	return k, nil
}

func (k *kimiTerminal) observeOutput(p []byte) {
	if k.status.onState != nil {
		_, _ = k.status.Write(p)
	}
}

func (k *kimiTerminal) monitor(input io.Writer, stop <-chan struct{}) error {
	if k.task == "" {
		return nil
	}
	timeout := time.After(60 * time.Second)
	for {
		select {
		case <-stop:
			return nil
		case <-timeout:
			return errors.New("Kimi did not become ready for its first task")
		case <-k.blocked:
			timeout = nil
		case <-k.ready:
			return submitTerminalPrompt(input, k.task, stop)
		}
	}
}
