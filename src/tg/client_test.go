package tg

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	tgapi "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"

	"github.com/Deimvis/tgrag/src/configs"
)

type stubResolver struct {
	primary func(ctx context.Context, dc int, list dcs.List) (transport.Conn, error)
}

func (r stubResolver) Primary(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return r.primary(ctx, dc, list)
}

func (r stubResolver) MediaOnly(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return nil, errors.New("media only unsupported")
}

func (r stubResolver) CDN(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	return nil, errors.New("cdn unsupported")
}

func newTestClient(t *testing.T, resolver dcs.Resolver, log *bytes.Buffer) *Client {
	t.Helper()
	cfg := configs.NewDefault(12345, "test-api-hash")
	cfg.Storage.DataDirectoryPath = t.TempDir()
	client := New(cfg, nil, nil)
	client.log = log
	client.resolver = resolver
	client.dialTimeout = 200 * time.Millisecond
	client.maxReconnectRetries = 2
	client.reconnectInitial = 5 * time.Millisecond
	client.reconnectMax = 10 * time.Millisecond
	return client
}

func TestClientRunFailsAfterBoundedRetries(t *testing.T) {
	var attempts atomic.Int32
	var log bytes.Buffer
	dialErr := errors.New("connection refused")
	client := newTestClient(t, stubResolver{
		primary: func(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
			attempts.Add(1)
			return nil, dialErr
		},
	}, &log)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.Login(ctx, nil)
	require.ErrorIs(t, err, dialErr)
	require.Equal(t, int32(3), attempts.Load())
	require.Contains(t, log.String(), "connecting to Telegram...")
	require.Contains(t, log.String(), "telegram connection failed:")
	require.Contains(t, log.String(), "connection refused")
}

func TestClientRunRespectsDialTimeout(t *testing.T) {
	var attempts atomic.Int32
	var log bytes.Buffer
	client := newTestClient(t, stubResolver{
		primary: func(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
			attempts.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}, &log)
	client.dialTimeout = 40 * time.Millisecond
	client.maxReconnectRetries = 1
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := client.Login(ctx, nil)
	elapsed := time.Since(start)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(2), attempts.Load())
	require.Less(t, elapsed, 2*time.Second)
	require.Contains(t, log.String(), "telegram connection failed:")
}

func TestClientRunReturnsContextErrorOnCancel(t *testing.T) {
	var log bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	client := newTestClient(t, stubResolver{
		primary: func(dialCtx context.Context, dc int, list dcs.List) (transport.Conn, error) {
			cancel()
			return nil, context.Canceled
		},
	}, &log)
	err := client.Login(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestReconnectionBackoffResetsAndStops(t *testing.T) {
	var log bytes.Buffer
	client := newTestClient(t, stubResolver{}, &log)
	b := client.newReconnectionBackoff()
	require.NotEqual(t, backoff.Stop, b.NextBackOff())
	require.NotEqual(t, backoff.Stop, b.NextBackOff())
	require.Equal(t, backoff.Stop, b.NextBackOff())
	b.Reset()
	require.NotEqual(t, backoff.Stop, b.NextBackOff())
	require.NotEqual(t, backoff.Stop, b.NextBackOff())
	require.Equal(t, backoff.Stop, b.NextBackOff())
}

func TestFloodWaitLogger(t *testing.T) {
	t.Run("logs wait within max", func(t *testing.T) {
		var log bytes.Buffer
		floodErr := tgerr.New(420, "FLOOD_WAIT_15")
		invoker := newFloodWaitLogger(&log, time.Minute).Handle(telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			return floodErr
		}))
		err := invoker.Invoke(context.Background(), nil, nil)
		require.ErrorIs(t, err, floodErr)
		require.Equal(t, "telegram rate limit: waiting 15s...\n", log.String())
	})
	t.Run("skips log above max", func(t *testing.T) {
		var log bytes.Buffer
		floodErr := tgerr.New(420, "FLOOD_WAIT_90")
		invoker := newFloodWaitLogger(&log, time.Minute).Handle(telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			return floodErr
		}))
		err := invoker.Invoke(context.Background(), nil, nil)
		require.ErrorIs(t, err, floodErr)
		require.Empty(t, log.String())
	})
	t.Run("ignores non flood error", func(t *testing.T) {
		var log bytes.Buffer
		boomErr := errors.New("boom")
		invoker := newFloodWaitLogger(&log, time.Minute).Handle(telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			return boomErr
		}))
		err := invoker.Invoke(context.Background(), nil, nil)
		require.ErrorIs(t, err, boomErr)
		require.Empty(t, log.String())
	})
}

func TestListDialogsFromApiLogsProgressAndFilters(t *testing.T) {
	var log bytes.Buffer
	client := newTestClient(t, stubResolver{}, &log)
	callCount := 0
	invoker := telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		callCount++
		box, ok := output.(*tgapi.MessagesDialogsBox)
		require.True(t, ok)
		if callCount == 1 {
			dialogList := make([]tgapi.DialogClass, 0, dialogBatchSize)
			messageList := make([]tgapi.MessageClass, 0, dialogBatchSize)
			userList := make([]tgapi.UserClass, 0, dialogBatchSize)
			for i := 1; i <= dialogBatchSize; i++ {
				userId := int64(i)
				dialogList = append(dialogList, &tgapi.Dialog{
					Peer:       &tgapi.PeerUser{UserID: userId},
					TopMessage: i,
				})
				messageList = append(messageList, &tgapi.Message{
					ID:     i,
					PeerID: &tgapi.PeerUser{UserID: userId},
					Date:   1000 - i,
				})
				userList = append(userList, &tgapi.User{
					ID:        userId,
					FirstName: "User",
					Bot:       i == 1,
				})
			}
			box.Dialogs = &tgapi.MessagesDialogsSlice{
				Count:    dialogBatchSize + 1,
				Dialogs:  dialogList,
				Messages: messageList,
				Users:    userList,
			}
			return nil
		}
		box.Dialogs = &tgapi.MessagesDialogs{
			Dialogs: []tgapi.DialogClass{
				&tgapi.Dialog{Peer: &tgapi.PeerUser{UserID: 200}, TopMessage: 200},
			},
			Messages: []tgapi.MessageClass{
				&tgapi.Message{ID: 200, PeerID: &tgapi.PeerUser{UserID: 200}, Date: 500},
			},
			Users: []tgapi.UserClass{
				&tgapi.User{ID: 200, FirstName: "Alice"},
			},
		}
		return nil
	})
	act, err := client.listDialogsFromApi(context.Background(), tgapi.NewClient(invoker))
	require.NoError(t, err)
	require.GreaterOrEqual(t, callCount, 2)
	require.Len(t, act, dialogBatchSize)
	require.Equal(t, int64(200), act[len(act)-1].Id)
	require.Equal(t, "Alice", act[len(act)-1].Title)
	require.Contains(t, log.String(), "loading chat list from Telegram...")
	require.Contains(t, log.String(), "loaded 100 dialogs (99 chats)...")
}

func TestListDialogsFromApiSkipsForbiddenTrailingChat(t *testing.T) {
	var log bytes.Buffer
	client := newTestClient(t, stubResolver{}, &log)
	callCount := 0
	var secondOffsetPeer tgapi.InputPeerClass
	invoker := telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		callCount++
		req, ok := input.(*tgapi.MessagesGetDialogsRequest)
		require.True(t, ok)
		box, ok := output.(*tgapi.MessagesDialogsBox)
		require.True(t, ok)
		if callCount == 1 {
			box.Dialogs = &tgapi.MessagesDialogsSlice{
				Count: 3,
				Dialogs: []tgapi.DialogClass{
					&tgapi.Dialog{Peer: &tgapi.PeerUser{UserID: 10}, TopMessage: 10},
					&tgapi.Dialog{Peer: &tgapi.PeerChat{ChatID: 766293871}, TopMessage: 20},
				},
				Messages: []tgapi.MessageClass{
					&tgapi.Message{ID: 10, PeerID: &tgapi.PeerUser{UserID: 10}, Date: 1000},
					&tgapi.Message{ID: 20, PeerID: &tgapi.PeerChat{ChatID: 766293871}, Date: 900},
				},
				Users: []tgapi.UserClass{
					&tgapi.User{ID: 10, FirstName: "Bob"},
				},
				Chats: []tgapi.ChatClass{
					&tgapi.ChatForbidden{ID: 766293871, Title: "Old Group"},
				},
			}
			return nil
		}
		secondOffsetPeer = req.OffsetPeer
		box.Dialogs = &tgapi.MessagesDialogs{
			Dialogs: []tgapi.DialogClass{
				&tgapi.Dialog{Peer: &tgapi.PeerUser{UserID: 20}, TopMessage: 30},
			},
			Messages: []tgapi.MessageClass{
				&tgapi.Message{ID: 30, PeerID: &tgapi.PeerUser{UserID: 20}, Date: 800},
			},
			Users: []tgapi.UserClass{
				&tgapi.User{ID: 20, FirstName: "Alice"},
			},
		}
		return nil
	})
	act, err := client.listDialogsFromApi(context.Background(), tgapi.NewClient(invoker))
	require.NoError(t, err)
	require.Equal(t, 2, callCount)
	require.Equal(t, &tgapi.InputPeerChat{ChatID: 766293871}, secondOffsetPeer)
	require.Len(t, act, 2)
	require.Equal(t, int64(10), act[0].Id)
	require.Equal(t, "Bob", act[0].Title)
	require.Equal(t, int64(20), act[1].Id)
	require.Equal(t, "Alice", act[1].Title)
}
