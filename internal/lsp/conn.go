package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"sync"
	"time"
)

// conn speaks JSON-RPC 2.0 with Content-Length framing.
type conn struct {
	w io.WriteCloser

	// Messages are queued: a server that stops reading must block neither the
	// callers, who have a time limit, nor each other.
	wmu   sync.Mutex
	queue [][]byte
	since time.Time // when the current write began, zero if none is running
	werr  error
	wake  chan struct{}

	mu     sync.Mutex
	next   int
	calls  map[int]chan message
	closed chan struct{}
	err    error
	// handle answers requests of the server and receives its notifications.
	handle func(method string, params json.RawMessage) any
}

type message struct {
	Version string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

const (
	contentModified = -32801
	serverCancelled = -32802
)

func newConn(r io.Reader, w io.WriteCloser, handle func(string, json.RawMessage) any) *conn {
	c := &conn{w: w, wake: make(chan struct{}, 1), calls: map[int]chan message{}, closed: make(chan struct{}), handle: handle}
	go c.read(bufio.NewReaderSize(r, 1<<16))
	go c.write()
	return c
}

func (c *conn) read(r *bufio.Reader) {
	err := func() error {
		for {
			h, err := textproto.NewReader(r).ReadMIMEHeader()
			if err != nil {
				return err
			}
			n, err := strconv.Atoi(h.Get("Content-Length"))
			if err != nil || n < 0 || n > 1<<28 {
				return fmt.Errorf("bad Content-Length %q", h.Get("Content-Length"))
			}
			body := make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return err
			}
			var m message
			if err := json.Unmarshal(body, &m); err != nil {
				return err
			}
			switch {
			case m.Method != "" && m.ID != nil:
				res, err := json.Marshal(c.handle(m.Method, m.Params))
				if err != nil {
					res = []byte("null")
				}
				c.send(message{ID: m.ID, Result: res})
			case m.Method != "":
				c.handle(m.Method, m.Params)
			case m.ID != nil:
				id, _ := strconv.Atoi(string(*m.ID))
				c.mu.Lock()
				ch := c.calls[id]
				delete(c.calls, id)
				c.mu.Unlock()
				if ch != nil {
					ch <- m
				}
			}
		}
	}()
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	close(c.closed)
}

func frame(m message) ([]byte, error) {
	m.Version = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return append([]byte(fmt.Sprintf("Content-Length: %d\r\n\r\n", len(b))), b...), nil
}

// send queues a message and never blocks.
func (c *conn) send(m message) error {
	b, err := frame(m)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.werr != nil {
		return c.werr
	}
	c.queue = append(c.queue, b)
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

// write sends the queued messages in order.
func (c *conn) write() {
	for {
		select {
		case <-c.wake:
		case <-c.closed:
			return
		}
		for {
			c.wmu.Lock()
			if len(c.queue) == 0 {
				c.since = time.Time{}
				c.wmu.Unlock()
				break
			}
			b := c.queue[0]
			c.queue = c.queue[1:]
			c.since = time.Now()
			c.wmu.Unlock()
			if _, err := c.w.Write(b); err != nil {
				c.wmu.Lock()
				c.werr, c.queue, c.since = err, nil, time.Time{}
				c.wmu.Unlock()
				return
			}
		}
	}
}

// stalled returns for how long the server has not taken the current message.
func (c *conn) stalled() time.Duration {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.since.IsZero() {
		return 0
	}
	return time.Since(c.since)
}

func (c *conn) notify(method string, params any) error {
	p, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(message{Method: method, Params: p})
}

func (c *conn) call(ctx context.Context, method string, params, result any) error {
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		p = b
	}
	ch := make(chan message, 1)
	c.mu.Lock()
	c.next++
	n := c.next
	c.calls[n] = ch
	c.mu.Unlock()
	id := json.RawMessage(strconv.Itoa(n))
	drop := func() {
		c.mu.Lock()
		delete(c.calls, n)
		c.mu.Unlock()
	}
	if err := c.send(message{ID: &id, Method: method, Params: p}); err != nil {
		drop()
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return m.Error
		}
		if result == nil || len(m.Result) == 0 {
			return nil
		}
		return json.Unmarshal(m.Result, result)
	case <-c.closed:
		drop()
		return errors.New("the server exited")
	case <-ctx.Done():
		drop()
		c.notify("$/cancelRequest", map[string]any{"id": n})
		return ctx.Err()
	}
}
