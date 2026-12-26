//go:build unittest

package bchain

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	zmq "github.com/pebbe/zmq4"
)

// SYSCOIN: wait for the real SUB handshake, avoiding sleeps between startup and shutdown.
func newTestSubscriber(t *testing.T, callback func(NotificationType)) (*MQ, *zmq.Socket) {
	t.Helper()
	ctx, err := zmq.NewContext()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctx.Term() })
	publisher, err := ctx.NewSocket(zmq.XPUB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = publisher.Close() })
	if err := publisher.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := publisher.SetRcvtimeo(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := publisher.Bind("tcp://127.0.0.1:*"); err != nil {
		t.Fatal(err)
	}
	endpoint, err := publisher.GetLastEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	topics := SubscriptionTopics{BlockSubscribe: "hashblock", BlockReceive: "hashblock"}
	mq, err := NewMQ(endpoint, nil, callback, topics)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mq.Shutdown(shutdown); err != nil {
			t.Errorf("final shutdown: %v", err)
		}
	})
	sub, err := publisher.RecvBytes(0)
	if err != nil || string(sub) != "\x01hashblock" {
		t.Fatalf("SUB handshake %q: %v", sub, err)
	}
	return mq, publisher
}

func TestMQShutdownIdle(t *testing.T) {
	mq, _ := newTestSubscriber(t, func(NotificationType) { t.Error("unexpected message") })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mq.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := mq.Shutdown(ctx); err != nil {
		t.Fatalf("completed shutdown: %v", err)
	}
}

func TestMQShutdownDuringNotification(t *testing.T) {
	received := make(chan NotificationType, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	mq, publisher := newTestSubscriber(t, func(n NotificationType) {
		received <- n
		<-release
	})
	if _, err := publisher.SendMessage("hashblock", make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case n := <-received:
		if n != NotificationNewBlock {
			t.Fatalf("got notification %v", n)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// A caller can leave early. Shutdown still has to finish exactly once for all other waiters.
	expired, stop := context.WithCancel(ctx)
	stop()
	if err := mq.Shutdown(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown with canceled context: %v", err)
	}
	done := make(chan error, 2)
	for range cap(done) {
		go func() { done <- mq.Shutdown(ctx) }()
	}
	unblock()
	for range cap(done) {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
