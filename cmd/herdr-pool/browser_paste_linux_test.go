//go:build linux

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

func TestBracketedPastePreservesMultilineUTF8Exactly(t *testing.T) {
	text := "héllo\nsecond line\t✓"
	want := append([]byte("\x1b[200~"), []byte(text)...)
	want = append(want, []byte("\x1b[201~")...)
	if got := bracketedPaste(text); !bytes.Equal(got, want) {
		t.Fatalf("paste = %q, want %q", got, want)
	}
}

func TestPasteBrowserTextRejectsTerminalControls(t *testing.T) {
	for _, text := range []string{"x\x1by", "x\ry", "x\x7fy", "x\x9by"} {
		if err := validateBrowserPasteText(text); err == nil {
			t.Errorf("accepted control-bearing text %q", text)
		}
	}
	if err := validateBrowserPasteText("line one\nline two\t✓"); err != nil {
		t.Fatal(err)
	}
}

func TestFramedAttachRPCFixture(t *testing.T) {
	request := map[string]any{"jsonrpc": "2.0", "id": 7, "method": "terminal.attach"}
	var out bytes.Buffer
	fixture := append(frameFixture(0, attachFrameData, []byte(`{"jsonrpc":"2.0","id":6,"result":{}}`)), frameFixture(0, attachFrameData, []byte(`{"jsonrpc":"2.0","id":7,"result":{"channel":9}}`))...)
	c := &framedAttach{r: bufio.NewReader(bytes.NewReader(fixture)), w: &out}
	if err := c.rpc(7, request); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(c.lastRPC, &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != float64(7) {
		t.Fatalf("reply id = %v", got["id"])
	}
	channel, kind, payload, err := readFrameFixture(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if channel != 0 || kind != attachFrameData || !strings.Contains(string(payload), `"method":"terminal.attach"`) {
		t.Fatalf("request frame = (%d,%d,%s)", channel, kind, payload)
	}
}

func TestWaitClosedConsumesOutputCreditsAndRequiresEmptyAck(t *testing.T) {
	output := frameFixture(9, attachFrameData, []byte("paint"))
	output = append(output, frameFixture(9, attachFrameClose, nil)...)
	var sent bytes.Buffer
	c := &framedAttach{r: bufio.NewReader(bytes.NewReader(output)), w: &sent}
	if err := c.waitClosed(9); err != nil {
		t.Fatal(err)
	}
	channel, kind, payload, err := readFrameFixture(sent.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if channel != 9 || kind != 1 || len(payload) != 4 || binary.LittleEndian.Uint32(payload) != uint32(len("paint")) {
		t.Fatalf("credit frame = (%d,%d,%v)", channel, kind, payload)
	}
}

func TestWaitClosedRejectsNonEmptyClose(t *testing.T) {
	c := &framedAttach{r: bufio.NewReader(bytes.NewReader(frameFixture(9, attachFrameClose, []byte(`{"reason":"exited"}`)))), w: &bytes.Buffer{}}
	if err := c.waitClosed(9); err == nil {
		t.Fatal("expected terminal exit to fail the close acknowledgment")
	}
}

func frameFixture(channel uint32, kind byte, payload []byte) []byte {
	b := make([]byte, 9+len(payload))
	binary.LittleEndian.PutUint32(b, channel)
	b[4] = kind
	binary.LittleEndian.PutUint32(b[5:], uint32(len(payload)))
	copy(b[9:], payload)
	return b
}

func readFrameFixture(b []byte) (uint32, byte, []byte, error) {
	c := &framedAttach{r: bufio.NewReader(bytes.NewReader(b))}
	return c.readFrame()
}
