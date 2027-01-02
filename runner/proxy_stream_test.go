package runner

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func find(s map[int32]*Subscriber, id int32) bool {
	for _, sub := range s {
		if sub.id == id {
			return true
		}
	}
	return false
}

func TestProxyStream(t *testing.T) {
	stream := NewProxyStream()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(_ int) {
			defer wg.Done()
			_ = stream.AddSubscriber()
		}(i)
	}
	wg.Wait()

	if got, exp := len(stream.subscribers), 10; got != exp {
		t.Errorf("expect subscribers count to be %d, got %d", exp, got)
	}

	doneCh := make(chan struct{})
	go func() {
		stream.Reload()
		doneCh <- struct{}{}
	}()

	var reloadCount atomic.Int32
	for _, sub := range stream.subscribers {
		wg.Add(1)
		go func(sub *Subscriber) {
			defer wg.Done()
			<-sub.msgCh
			reloadCount.Add(1)
		}(sub)
	}
	wg.Wait()
	<-doneCh

	if got, exp := reloadCount.Load(), int32(10); got != exp {
		t.Errorf("expect reloadCount %d, got %d", exp, got)
	}

	stream.RemoveSubscriber(2)
	if find(stream.subscribers, 2) {
		t.Errorf("expected subscriber 2 not to be found")
	}

	stream.AddSubscriber()
	if !find(stream.subscribers, 11) {
		t.Errorf("expected subscriber 11 to be found")
	}

	stream.Stop()
	if got, exp := len(stream.subscribers), 0; got != exp {
		t.Errorf("expected subscribers count to be %d, got %d", exp, got)
	}
}

func TestBuildFailureMessage(t *testing.T) {
	stream := NewProxyStream()
	sub := stream.AddSubscriber()

	msg := BuildFailedMsg{
		Error:   "build failed",
		Command: "go build",
		Output:  "error output",
	}

	go stream.BuildFailed(msg)

	received := <-sub.msgCh
	assert.Equal(t, StreamMessageBuildFailed, received.Type)
	assert.Equal(t, msg, received.Data)
}

func TestStreamMessageAsSSE(t *testing.T) {
	t.Parallel()

	msg := StreamMessage{Type: StreamMessageReload, Data: nil}
	assert.Equal(t, "event: reload\ndata: null\n\n", msg.AsSSE())
}

type failingMarshaler struct {
	err error
}

func (f failingMarshaler) MarshalJSON() ([]byte, error) {
	return nil, f.err
}

func TestStringifyMarshalError(t *testing.T) {
	t.Parallel()

	result := stringify(make(chan int))
	assert.Contains(t, result, "Failed to marshal message")
}

func TestStringifyMarshalErrorProducesValidJSONAndSSE(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		val  any
		want string
	}{
		{
			name: "raw json error with quotes",
			val:  json.RawMessage(`{"a": "b" "c"}`),
			want: `invalid character '"'`,
		},
		{
			name: "custom error with quotes backslashes and newlines",
			val:  failingMarshaler{err: errors.New("bad \"quote\" \\\nsecond line")},
			want: "bad \"quote\" \\\nsecond line",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := stringify(tt.val)
			require.True(t, json.Valid([]byte(result)), "expected valid JSON, got %q", result)

			var payload struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(result), &payload))
			assert.Contains(t, payload.Error, "Failed to marshal message: ")
			assert.Contains(t, payload.Error, tt.want)

			sse := StreamMessage{Type: StreamMessageBuildFailed, Data: tt.val}.AsSSE()
			require.True(t, strings.HasSuffix(sse, "\n\n"))
			lines := strings.Split(strings.TrimSuffix(sse, "\n\n"), "\n")
			assert.Len(t, lines, 2, "SSE payload must stay on a single data line")
		})
	}
}

func TestProxyStreamRemoveUnknownSubscriber(t *testing.T) {
	t.Parallel()

	stream := NewProxyStream()
	_ = stream.AddSubscriber()
	before := len(stream.subscribers)

	assert.NotPanics(t, func() {
		stream.RemoveSubscriber(999)
	})
	assert.Len(t, stream.subscribers, before)
}

func TestProxyStreamReloadAndBuildFailedNoSubscribers(t *testing.T) {
	t.Parallel()

	stream := NewProxyStream()

	assert.NotPanics(t, func() {
		stream.Reload()
	})

	assert.NotPanics(t, func() {
		stream.BuildFailed(BuildFailedMsg{Error: "err", Command: "go build", Output: "out"})
	})
}

func TestProxyStreamConcurrentBroadcastAndLifecycle(t *testing.T) {
	t.Parallel()

	stream := NewProxyStream()
	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				sub := stream.AddSubscriber()
				done := make(chan struct{})
				go func() {
					defer close(done)
					for range sub.msgCh {
					}
				}()
				stream.Reload()
				stream.BuildFailed(BuildFailedMsg{Error: "err", Command: "go build", Output: "out"})
				stream.RemoveSubscriber(sub.id)
				<-done
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 10 {
			stream.Stop()
		}
	}()

	wg.Wait()
}

func TestProxyStreamSlowSubscriberDoesNotBlockBroadcast(t *testing.T) {
	t.Parallel()

	stream := NewProxyStream()
	slow := stream.AddSubscriber()
	active := stream.AddSubscriber()
	t.Cleanup(stream.Stop)

	done := make(chan struct{})
	go func() {
		stream.BuildFailed(BuildFailedMsg{Error: "err", Command: "go build", Output: "out"})
		stream.Reload()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "broadcast blocked on slow subscriber")
	}

	msg := <-active.msgCh
	require.Equal(t, StreamMessageReload, msg.Type)

	slowMsg := <-slow.msgCh
	require.Equal(t, StreamMessageReload, slowMsg.Type)
}

func TestProxyStreamStopDoesNotReuseSubscriberIDs(t *testing.T) {
	t.Parallel()

	stream := NewProxyStream()
	oldSub := stream.AddSubscriber()
	stream.Stop()

	// A subscriber added after Stop must not reuse oldSub's ID, or a late
	// RemoveSubscriber(oldSub.id) from before Stop would close and remove it.
	newSub := stream.AddSubscriber()
	t.Cleanup(stream.Stop)
	require.NotEqual(t, oldSub.id, newSub.id)

	stream.RemoveSubscriber(oldSub.id)

	stream.Reload()
	select {
	case msg, ok := <-newSub.msgCh:
		require.True(t, ok, "new subscriber channel was closed by stale RemoveSubscriber")
		require.Equal(t, StreamMessageReload, msg.Type)
	case <-time.After(time.Second):
		require.FailNow(t, "new subscriber did not receive reload")
	}
}
