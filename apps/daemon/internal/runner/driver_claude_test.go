package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestClaudeSteerAllowsOutputDuringBlockedInput(t *testing.T) {
	for _, pipeFails := range []bool{false, true} {
		name := "write completes"
		if pipeFails {
			name = "write fails"
		}
		t.Run(name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			d := NewSessionDriver("").(*stdioDriver)
			p := &claudeProtocol{pending: []string{"original"}}
			turn := &driverTurn{done: make(chan struct{})}
			d.input, d.proto, d.turn, d.cmd = writer, p, turn, &exec.Cmd{}

			steered := make(chan error, 1)
			go func() {
				steered <- p.steer(ctx, d, turn, strings.Repeat("x", 1<<20), SendSteer)
			}()
			if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			input := bufio.NewReader(reader)
			if _, err := input.Peek(1); err != nil {
				t.Fatal(err)
			}
			outputConsumed := make(chan struct{})
			go func() {
				d.onLine([]byte(`{"type":"result","user_message_uuid":"original","result":"started"}`))
				close(outputConsumed)
			}()
			select {
			case <-outputConsumed:
			case <-time.After(time.Second):
				t.Fatal("Claude stdout reader blocked behind the stdin write")
			}
			select {
			case <-turn.done:
				t.Fatal("result finished the turn while steering was still in flight")
			default:
			}

			if pipeFails {
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				if err := <-steered; err == nil {
					t.Fatal("expected a steering write error")
				}
			} else {
				if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				line, err := input.ReadBytes('\n')
				if err != nil {
					t.Fatal(err)
				}
				if err := <-steered; err != nil {
					t.Fatal(err)
				}
				var request struct{ UUID string }
				if err := json.Unmarshal(line, &request); err != nil || request.UUID == "" {
					t.Fatalf("invalid steering input: %v", err)
				}
				result, err := json.Marshal(map[string]string{"type": "result", "user_message_uuid": request.UUID, "result": "steered"})
				if err != nil {
					t.Fatal(err)
				}
				d.onLine(result)
			}
			select {
			case <-turn.done:
			case <-ctx.Done():
				t.Fatal("Claude kept the turn open after all inputs settled")
			}
		})
	}
}
