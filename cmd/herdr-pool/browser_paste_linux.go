//go:build linux

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	attachFrameData  = byte(0)
	attachFrameClose = byte(2)
	attachFrameMax   = 16 << 20
)

// pasteBrowserText writes one bracketed paste to an already verified local
// terminal. It never uses the desktop clipboard or sends key, resize, or focus
// events. The caller must pass sanitized text; this function rejects terminal
// control bytes that could escape the bracketed-paste envelope.
func pasteBrowserText(ctx context.Context, terminal, text string) error {
	if terminal == "" || strings.ContainsAny(terminal, "/\x00\r\n") {
		return errors.New("invalid terminal identifier")
	}
	if err := validateBrowserPasteText(text); err != nil {
		return err
	}
	if ctx == nil {
		return errors.New("nil context")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var target struct {
		Address string `json:"address"`
		State   string `json:"state"`
		Cols    uint16 `json:"cols"`
		Rows    uint16 `json:"rows"`
	}
	if !readCoreJSON(ctx, &target, "get", "--json", terminal) || target.Address != terminal || target.State != "live" || target.Cols == 0 || target.Rows == 0 {
		return errors.New("terminal is no longer the verified live target")
	}

	cmd := exec.CommandContext(ctx, "hc", "connect")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start hc connect: %w", err)
	}
	waited := false
	defer func() {
		_ = stdin.Close()
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	conn := &framedAttach{r: bufio.NewReader(stdout), w: stdin}
	if err := conn.hello(); err != nil {
		return err
	}
	if err := conn.rpc(2, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "terminal.attach", "params": map[string]any{"terminal": terminal, "cols": target.Cols, "rows": target.Rows, "resumed": true, "history": 0}}); err != nil {
		return err
	}
	var reply struct {
		Result struct {
			Channel uint32 `json:"channel"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(conn.lastRPC, &reply); err != nil {
		return err
	}
	if reply.Error != nil {
		return fmt.Errorf("terminal.attach failed: %v", reply.Error)
	}
	if reply.Result.Channel == 0 {
		return errors.New("terminal.attach returned invalid channel")
	}

	if err := conn.frame(reply.Result.Channel, attachFrameData, bracketedPaste(text)); err != nil {
		return err
	}
	if err := conn.frame(reply.Result.Channel, attachFrameClose, nil); err != nil {
		return err
	}
	if err := conn.waitClosed(reply.Result.Channel); err != nil {
		return err
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		waited = true
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("hc connect: %w", err)
	}
	waited = true
	return nil
}

func validateBrowserPasteText(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("paste text is not valid UTF-8")
	}
	for _, r := range text {
		if (r < 0x20 && r != '\n' && r != '\t') || (r >= 0x7f && r <= 0x9f) {
			return fmt.Errorf("paste text contains terminal control character U+%04X", r)
		}
	}
	return nil
}

func bracketedPaste(text string) []byte { return []byte("\x1b[200~" + text + "\x1b[201~") }

type framedAttach struct {
	r       *bufio.Reader
	w       io.Writer
	lastRPC []byte
}

func (c *framedAttach) hello() error {
	request := []byte(`{"jsonrpc":"2.0","id":1,"method":"hello","params":{"framed":true}}` + "\n")
	if _, err := c.w.Write(request); err != nil {
		return err
	}
	line, err := readBoundedLine(c.r, 64<<10)
	if err != nil {
		return err
	}
	var response struct {
		ID    json.RawMessage `json:"id"`
		Error any             `json:"error"`
	}
	if err := json.Unmarshal(line, &response); err != nil {
		return err
	}
	if string(response.ID) != "1" {
		return errors.New("unexpected hc hello response")
	}
	if response.Error != nil {
		return fmt.Errorf("hc hello failed: %v", response.Error)
	}
	return nil
}

func readBoundedLine(r *bufio.Reader, max int) ([]byte, error) {
	line := make([]byte, 0, 256)
	for len(line) < max {
		b, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		line = append(line, b)
		if b == '\n' {
			return line, nil
		}
	}
	return nil, errors.New("hc hello response exceeds limit")
}

func (c *framedAttach) rpc(id int, request any) error {
	b, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if err := c.frame(0, attachFrameData, b); err != nil {
		return err
	}
	for {
		ch, kind, payload, err := c.readFrame()
		if err != nil {
			return err
		}
		if ch == 0 && kind == attachFrameData {
			var m struct {
				ID json.RawMessage `json:"id"`
			}
			if json.Unmarshal(payload, &m) == nil && string(m.ID) == fmt.Sprint(id) {
				c.lastRPC = payload
				return nil
			}
		}
	}
}

func (c *framedAttach) frame(channel uint32, kind byte, payload []byte) error {
	if len(payload) > attachFrameMax {
		return errors.New("hc frame exceeds limit")
	}
	h := make([]byte, 9)
	binary.LittleEndian.PutUint32(h, channel)
	h[4] = kind
	binary.LittleEndian.PutUint32(h[5:], uint32(len(payload)))
	if err := writeFramePart(c.w, h); err != nil {
		return err
	}
	return writeFramePart(c.w, payload)
}

func writeFramePart(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (c *framedAttach) waitClosed(channel uint32) error {
	for {
		ch, kind, payload, err := c.readFrame()
		if err != nil {
			return err
		}
		if ch != channel {
			continue
		}
		switch kind {
		case attachFrameData:
			credit := make([]byte, 4)
			binary.LittleEndian.PutUint32(credit, uint32(len(payload)))
			if err := c.frame(channel, 1, credit); err != nil {
				return err
			}
		case attachFrameClose:
			if len(payload) != 0 {
				return fmt.Errorf("terminal closed attach stream: %s", payload)
			}
			return nil
		}
	}
}

func (c *framedAttach) readFrame() (uint32, byte, []byte, error) {
	h := make([]byte, 9)
	if _, err := io.ReadFull(c.r, h); err != nil {
		return 0, 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[5:])
	if n > attachFrameMax {
		return 0, 0, nil, errors.New("hc frame exceeds limit")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(c.r, p); err != nil {
		return 0, 0, nil, err
	}
	return binary.LittleEndian.Uint32(h), h[4], p, nil
}
