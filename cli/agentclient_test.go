package main

import (
	"bufio"
	"bytes"
	"net"
	"testing"
	"time"
)

// answerWith runs exchange against an agent that sends reply, and returns how many
// bytes of it were taken.
func answerWith(t *testing.T, reply []byte) (resp *agentResponse, taken int, err error) {
	t.Helper()
	client, agent := net.Pipe()
	sent := make(chan int, 1)
	go func() {
		defer agent.Close()
		n := 0
		if _, err := bufio.NewReader(agent).ReadBytes('\n'); err == nil {
			n, _ = agent.Write(reply) //nolint:errcheck // ends early when the client hangs up
		}
		sent <- n
	}()
	resp, err = exchange(client, agentRequest{Op: agentOpStatus}, 30*time.Second)
	client.Close()
	return resp, <-sent, err
}

// An answer that does not end must not fill the memory of the command.
func TestExchange_StopsReadingATooLargeAnswer(t *testing.T) {
	_, taken, err := answerWith(t, bytes.Repeat([]byte(" "), 3*maxReplySize))
	if err == nil {
		t.Error("the answer was accepted")
	}
	if taken > maxReplySize+1 {
		t.Errorf("read %d bytes, want at most %d", taken, maxReplySize+1)
	}
}

// The largest answer, with and without its newline, is one the app takes too.
func TestExchange_TakesTheLargestAnswer(t *testing.T) {
	largest := append([]byte(`{"ok":true}`), bytes.Repeat([]byte(" "), maxReplySize-len(`{"ok":true}`))...)
	for name, reply := range map[string][]byte{"newline": append(bytes.Clone(largest), '\n'), "no newline": largest} {
		if resp, _, err := answerWith(t, reply); err != nil || !resp.OK {
			t.Errorf("%s: resp %v, error %v", name, resp, err)
		}
	}
	if _, _, err := answerWith(t, append(bytes.Clone(largest), ' ', '\n')); err == nil {
		t.Error("one byte more was accepted")
	}
}
