package bchain

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/golang/glog"
	zmq "github.com/pebbe/zmq4"
)

type SubscriptionTopics struct {
	BlockSubscribe string
	BlockReceive   string
	TxSubscribe    string
	TxReceive      string
}

// MQ is message queue listener handle
type MQ struct {
	context    *zmq.Context
	socket     *zmq.Socket
	subs       SubscriptionTopics
	stopOnce   sync.Once
	terminated chan error
	finished   chan struct{}
	err        error
}

type CurveConfig struct {
	PublicKey string `json:"public_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
	ServerKey string `json:"server_key,omitempty"`
}

// NotificationType is type of notification
type NotificationType int

const (
	// NotificationUnknown is unknown
	NotificationUnknown NotificationType = iota
	// NotificationNewBlock message is sent when there is a new block to be imported
	NotificationNewBlock NotificationType = iota
	// NotificationNewTx message is sent when there is a new mempool transaction
	NotificationNewTx NotificationType = iota
)

// NewMQ creates new Bitcoind ZeroMQ listener
// callback function receives messages
func NewMQ(binding string, curve *CurveConfig, callback func(NotificationType), subs SubscriptionTopics) (mq *MQ, err error) {
	ctx, err := zmq.NewContext()
	if err != nil {
		return nil, err
	}
	socket, err := ctx.NewSocket(zmq.SUB)
	if err != nil {
		_ = ctx.Term()
		return nil, err
	}
	defer func() {
		if mq == nil {
			_ = socket.Close()
			_ = ctx.Term()
		}
	}()
	if subs.BlockSubscribe != "" {
		if err := socket.SetSubscribe(subs.BlockSubscribe); err != nil {
			return nil, err
		}
	}
	if subs.TxSubscribe != "" {
		if err := socket.SetSubscribe(subs.TxSubscribe); err != nil {
			return nil, err
		}
	}

	if curve != nil {
		err = socket.SetCurveServerkey(curve.ServerKey)
		if err != nil {
			return nil, err
		}
		publicKey := curve.PublicKey
		secretKey := curve.SecretKey
		if publicKey == "" || secretKey == "" {
			// generate new keypair
			publicKey, secretKey, err = zmq.NewCurveKeypair()
			if err != nil {
				return nil, err
			}
		}

		err = socket.SetCurvePublickey(publicKey)
		if err != nil {
			return nil, err
		}
		err = socket.SetCurveSecretkey(secretKey)
		if err != nil {
			return nil, err
		}
	}

	// for now do not use raw subscriptions - we would have to handle skipped/lost notifications from zeromq
	// on each notification we do sync or syncmempool respectively
	// socket.SetSubscribe("rawblock")
	// socket.SetSubscribe("rawtx")
	err = socket.Connect(binding)
	if err != nil {
		return nil, err
	}
	glog.Info("MQ listening to ", binding)
	mq = &MQ{
		context: ctx, socket: socket, subs: subs,
		terminated: make(chan error), finished: make(chan struct{}),
	}
	go mq.run(callback)
	return mq, nil
}

// SYSCOIN: terminating the private context interrupts Recv and waits for socket close.
// Only the receive loop may touch the socket after startup.
func (mq *MQ) stop() {
	mq.stopOnce.Do(func() {
		go func() { mq.terminated <- mq.context.Term() }()
	})
}

func (mq *MQ) run(callback func(NotificationType)) {
	defer func() {
		if r := recover(); r != nil {
			glog.Error("MQ loop recovered from ", r)
			mq.err = errors.New("MQ listener stopped unexpectedly")
		}
		mq.stop()
		closeErr := mq.socket.Close()
		mq.err = errors.Join(mq.err, closeErr, <-mq.terminated)
		glog.Info("MQ loop terminated")
		close(mq.finished)
	}()
	repeatedError := false
	for {
		msg, err := mq.socket.RecvMessageBytes(0)
		if err != nil {
			if zmq.AsErrno(err) == zmq.Errno(zmq.ETERM) {
				break
			}
			// suppress logging of error for the first time
			// programs built with Go 1.14 will receive more signals
			// the error should be resolved by retrying the call
			// see https://golang.org/doc/go1.14#runtime
			if repeatedError {
				glog.Error("MQ RecvMessageBytes error ", err, ", ", zmq.AsErrno(err))
			}
			repeatedError = true
			time.Sleep(100 * time.Millisecond)
		} else {
			repeatedError = false
		}

		if len(msg) >= 2 { // we received at least topic and payload
			var nt NotificationType
			switch string(msg[0]) {
			case mq.subs.BlockReceive:
				nt = NotificationNewBlock
			case mq.subs.TxReceive:
				nt = NotificationNewTx
			default:
				nt = NotificationUnknown
				glog.Infof("MQ: NotificationUnknown %v", string(msg[0]))
			}
			if glog.V(2) {
				sequence := uint32(0)
				if len(msg[len(msg)-1]) == 4 {
					sequence = binary.LittleEndian.Uint32(msg[len(msg)-1])
				}
				glog.Infof("MQ: %v %s-%d", nt, string(msg[0]), sequence)
			}
			callback(nt)
		}
	}
}

// Shutdown stops the listener. A caller timeout does not interrupt cleanup.
func (mq *MQ) Shutdown(ctx context.Context) error {
	if mq.finished == nil {
		return nil
	}
	select {
	case <-mq.finished:
		return mq.err
	default:
	}
	mq.stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-mq.finished:
		return mq.err
	}
}
