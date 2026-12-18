package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/rabbitmq/amqp091-go"
)

// RetryPublisher publishes a failed delivery to a retry tier exchange and waits
// for broker publisher confirmation before returning.
type RetryPublisher interface {
	PublishRetry(ctx context.Context, exchange, routingKey string, msg amqp091.Publishing) error
	Close() error
}

// RetryChannelOpener opens a fresh PublisherChannel for confirmed retry publishes.
type RetryChannelOpener func() (PublisherChannel, error)

// ConfirmedRetryPublisher serializes retry publishes over a dedicated
// publisher-confirm channel and automatically reopens the channel if publishing
// or confirmation fails.
type ConfirmedRetryPublisher struct {
	mu            sync.Mutex
	opener        RetryChannelOpener
	channel       PublisherChannel
	confirmations <-chan amqp091.Confirmation
	logger        *slog.Logger
}

var _ RetryPublisher = (*ConfirmedRetryPublisher)(nil)

// NewConfirmedRetryPublisher opens an initial confirmed publish channel using
// opener and returns a synchronized RetryPublisher.
func NewConfirmedRetryPublisher(opener RetryChannelOpener, opts ...Option) (*ConfirmedRetryPublisher, error) {
	if opener == nil {
		return nil, errors.New("retry channel opener is required")
	}
	o := applyOptions(opts)
	p := &ConfirmedRetryPublisher{
		opener: opener,
		logger: o.logger,
	}
	if err := p.reopenLocked(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *ConfirmedRetryPublisher) reopenLocked() error {
	p.closeLocked()

	ch, err := p.opener()
	if err != nil {
		return fmt.Errorf("open retry publish channel: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return fmt.Errorf("enable retry publisher confirms: %w", err)
	}
	confirmations := ch.NotifyPublish(make(chan amqp091.Confirmation, 1))
	p.channel = ch
	p.confirmations = confirmations
	return nil
}

func (p *ConfirmedRetryPublisher) closeLocked() {
	if p.channel != nil {
		_ = p.channel.Close()
		p.channel = nil
		p.confirmations = nil
	}
}

// PublishRetry publishes msg to (exchange, routingKey) and blocks until the
// broker confirms receipt or ctx is cancelled. On any publish or confirmation
// failure, the underlying channel is closed so the next call reopens a fresh one.
func (p *ConfirmedRetryPublisher) PublishRetry(ctx context.Context, exchange, routingKey string, msg amqp091.Publishing) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.channel == nil {
		if err := p.reopenLocked(); err != nil {
			return err
		}
	}

	if err := p.channel.Publish(exchange, routingKey, false, false, msg); err != nil {
		p.closeLocked()
		return fmt.Errorf("publish retry message: %w", err)
	}

	select {
	case confirm, ok := <-p.confirmations:
		if !ok {
			p.closeLocked()
			return errors.New("retry publish confirmation channel closed")
		}
		if !confirm.Ack {
			p.closeLocked()
			return errors.New("retry publish not acknowledged by broker")
		}
		return nil
	case <-ctx.Done():
		p.closeLocked()
		return ctx.Err()
	}
}

// Close closes the underlying publish channel if open.
func (p *ConfirmedRetryPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.channel == nil {
		return nil
	}
	err := p.channel.Close()
	p.channel = nil
	p.confirmations = nil
	return err
}
