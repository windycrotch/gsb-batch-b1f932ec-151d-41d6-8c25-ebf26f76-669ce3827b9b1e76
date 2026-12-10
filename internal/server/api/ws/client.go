package ws

import (
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 4096
	// sendBufferSize bounds per-connection outbound queue. Position updates are
	// continuous state, so a full queue causes frame drops for a slow consumer
	// rather than head-of-line blocking the whole room.
	sendBufferSize = 256
)

type Client struct {
	Hub      *Hub
	Conn     *websocket.Conn
	Send     chan []byte
	RoomID   string
	PlayerID string
	Nickname string

	// gen is the seat generation assigned when this connection registered.
	// A newer connection for the same (room, player) bumps the seat generation
	// and supersedes this one; late teardown of a stale connection is fenced
	// by comparing generations / the hub's client registry.
	gen uint64

	sendCloseOnce sync.Once
}

// closeSend closes the outbound channel exactly once. All sends to Send are
// performed while the Hub read-lock is held, while closeSend runs under the
// Hub write-lock (in the single Run goroutine), so no send can race a close.
func (c *Client) closeSend() {
	c.sendCloseOnce.Do(func() {
		close(c.Send)
	})
}

func (c *Client) ReadPump() {
	defer func() {
		c.Hub.unregister <- c
		c.Conn.Close()
	}()

	c.Conn.SetReadLimit(maxMessageSize)
	c.Conn.SetReadDeadline(time.Now().Add(pongWait))
	c.Conn.SetPongHandler(func(string) error {
		c.Conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, message, err := c.Conn.ReadMessage()
		if err != nil {
			break
		}
		c.Hub.HandleMessage(c, message)
	}
}

func (c *Client) WritePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.Conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.Send:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}
		case <-ticker.C:
			c.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
