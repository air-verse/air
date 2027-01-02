package runner

import (
	"encoding/json"
	"sync"
	"sync/atomic"
)

type ProxyStream struct {
	mu          sync.Mutex
	subscribers map[int32]*Subscriber
	count       atomic.Int32
}

type StreamMessageType string

const (
	StreamMessageReload      StreamMessageType = "reload"
	StreamMessageBuildFailed StreamMessageType = "build-failed"
)

type StreamMessage struct {
	Type StreamMessageType
	Data interface{}
}

type BuildFailedMsg struct {
	Error   string `json:"error"`
	Command string `json:"command"`
	Output  string `json:"output"`
}

type Subscriber struct {
	id    int32
	msgCh chan StreamMessage
}

func NewProxyStream() *ProxyStream {
	return &ProxyStream{subscribers: make(map[int32]*Subscriber)}
}

func (stream *ProxyStream) Stop() {
	stream.mu.Lock()
	defer stream.mu.Unlock()

	for id, sub := range stream.subscribers {
		close(sub.msgCh)
		delete(stream.subscribers, id)
	}
	// Keep count monotonic so a late RemoveSubscriber from before Stop cannot
	// close a subscriber added afterwards with the same ID.
}

func (stream *ProxyStream) AddSubscriber() *Subscriber {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	id := stream.count.Add(1)

	sub := &Subscriber{id: id, msgCh: make(chan StreamMessage, 1)}
	stream.subscribers[id] = sub
	return sub
}

func (stream *ProxyStream) RemoveSubscriber(id int32) {
	stream.mu.Lock()
	defer stream.mu.Unlock()

	if sub, ok := stream.subscribers[id]; ok {
		close(sub.msgCh)
		delete(stream.subscribers, id)
	}
}

func (stream *ProxyStream) broadcast(msg StreamMessage) {
	stream.mu.Lock()
	defer stream.mu.Unlock()

	for _, sub := range stream.subscribers {
		// Only broadcast sends, and the buffer holds one message, so one of the
		// cases is always ready and this never blocks on a slow subscriber.
		for sent := false; !sent; {
			select {
			case sub.msgCh <- msg:
				sent = true
			case <-sub.msgCh: // drop the stale message
			}
		}
	}
}

func (stream *ProxyStream) Reload() {
	stream.broadcast(StreamMessage{
		Type: StreamMessageReload,
		Data: nil,
	})
}

func (stream *ProxyStream) BuildFailed(err BuildFailedMsg) {
	stream.broadcast(StreamMessage{
		Type: StreamMessageBuildFailed,
		Data: err,
	})
}

func (m StreamMessage) AsSSE() string {
	s := "event: " + string(m.Type) + "\n"
	s += "data: " + stringify(m.Data) + "\n"
	return s + "\n"
}

func stringify(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Marshaling a struct with a single string field cannot fail.
		b, _ = json.Marshal(struct {
			Error string `json:"error"`
		}{
			Error: "Failed to marshal message: " + err.Error(),
		})
		return string(b)
	}
	return string(b)
}
