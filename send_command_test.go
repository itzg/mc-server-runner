package main

import (
	"bytes"
	"testing"
	"time"

	"go.uber.org/zap"
)

// Without RCON, the announcement and the stop command both go to the console of
// the server, which only sees them as two commands when each is on its own line.
func TestStopViaConsoleAfterAnnouncement(t *testing.T) {
	const stopLine = "stop\n"

	tests := []struct {
		name     string
		announce func(logger *zap.Logger, stdin *bytes.Buffer)
		expected string
	}{
		{
			name: "default announcement",
			announce: func(logger *zap.Logger, stdin *bytes.Buffer) {
				announceStop(logger, stdin, 10*time.Second)
			},
			expected: "say Server shutting down in 10 seconds\n" + stopLine,
		},
		{
			name: "custom command",
			announce: func(logger *zap.Logger, stdin *bytes.Buffer) {
				runStopDelayCommand(logger, stdin, "say Bye")
			},
			expected: "say Bye\n" + stopLine,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ENABLE_RCON", "false")
			logger := zap.NewNop()

			var stdin bytes.Buffer
			tt.announce(logger, &stdin)
			stopViaConsole(logger, &stdin, "stop")

			if stdin.String() != tt.expected {
				t.Errorf("got %q, expected %q", stdin.String(), tt.expected)
			}
		})
	}
}
