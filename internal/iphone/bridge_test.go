package iphone

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios/xpc"
)

func TestLiveOnlyTextSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	const phoneText = "  hello\n🍏\n"
	const desktopText = "one\ntwo"
	events := make(chan struct{}, 8)
	pushed := make(chan string, 2)
	desktop := fakeDesktop{changes: make(chan struct{}, 1), pushed: pushed}

	desktop.text = desktopText
	desktop.changes <- struct{}{}
	text := func(count int64, s string) snapshot {
		return snapshot{revision{"board", count}, []any{dict{"types": []any{textTypes[0]}, "data": dict{textTypes[0]: dict{"data": []byte(s)}}}}}
	}
	own := text(2, desktopText)
	copy := text(3, phoneText)
	large := text(4, strings.Repeat("🍏", 26))
	responses := []snapshot{
		text(1, "preexisting"), own, own, copy, copy, copy, large, large,
		{revision{"board", 5}, []any{dict{"types": []any{"public.jpeg"}}}},
		{revision{"board", 6}, nil},
	}
	var calls []string
	request := func(req dict) (snapshot, error) {
		if len(responses) == 0 {
			t.Fatal("unexpected request")
		}
		reply := responses[0]
		responses = responses[1:]
		if req["command"] == "SET" {
			calls = append(calls, "SET")
			// Deliver notifications before the device acknowledges our write.
			for range 6 {
				events <- struct{}{}
			}
			close(events)
			var wire bytes.Buffer
			if err := xpc.EncodeMessage(&wire, xpc.Message{Body: req}); err != nil {
				t.Fatal(err)
			}
			decoded, err := xpc.DecodeMessage(&wire)
			if err != nil {
				t.Fatal(err)
			}
			got := snapshot{items: decoded.Body["items"].([]any)}
			if !got.offersText() || got.text() != desktopText {
				t.Fatalf("bad SET: %+v", got)
			}
		} else {
			for policy := range req["dataPolicy"].(dict) {
				calls = append(calls, policy)
			}
		}
		return reply, nil
	}
	var states []bool
	err := syncText(ctx, request, events, desktop, 100, func(ready bool) {
		states = append(states, ready)
	})
	if err == nil || err.Error() != "iPhone notifications stopped" {
		t.Fatalf("sync: %v", err)
	}
	if len(states) != 2 || !states[0] || states[1] {
		t.Fatalf("unexpected ready transitions: %v", states)
	}
	want := "allPromised SET allPromised allPromised promiseSecondary allPromised allPromised promiseSecondary allPromised allPromised"
	if strings.Join(calls, " ") != want {
		t.Errorf("unexpected operations %v", calls)
	}
	if len(pushed) != 1 || <-pushed != phoneText {
		t.Error("expected exactly one unmodified phone copy")
	}
}

func TestSyncTextListedAfterRichFormats(t *testing.T) {
	const rich = "com.apple.uikit.attributedstring"
	const message = "copied from Messages"
	messages := []any{rich, textTypes[0]}
	notes := []any{textTypes[0], rich}
	for _, tc := range []struct {
		name      string
		types     []any
		secondary dict
		resolved  dict
		want      []string
		policies  string
	}{
		{
			name:      "messages with missing plain text",
			types:     messages,
			secondary: dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{}},
			resolved:  dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{"data": []byte(message)}},
			want:      []string{message},
			policies:  "allPromised allPromised promiseSecondary allResolved",
		},
		{
			name:      "messages with empty plain text",
			types:     messages,
			secondary: dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{"data": []byte{}}},
			resolved:  dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{"data": []byte(message)}},
			want:      []string{message},
			policies:  "allPromised allPromised promiseSecondary allResolved",
		},
		{
			name:      "messages with plain text already sent",
			types:     messages,
			secondary: dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{"data": []byte(message)}},
			resolved:  dict{rich: dict{"data": []byte("rich")}, textTypes[0]: dict{"data": []byte("resolved again")}},
			want:      []string{message},
			policies:  "allPromised allPromised promiseSecondary",
		},
		{
			name:      "notes with empty plain text first",
			types:     notes,
			secondary: dict{textTypes[0]: dict{"data": []byte{}}, rich: dict{}},
			resolved:  dict{textTypes[0]: dict{"data": []byte(message)}, rich: dict{"data": []byte("rich")}},
			policies:  "allPromised allPromised promiseSecondary",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			pushed := make(chan string, 4)
			desktop := fakeDesktop{changes: make(chan struct{}, 1), pushed: pushed}

			events := make(chan struct{}, 1)
			events <- struct{}{}
			close(events)
			var policies []string
			request := func(req dict) (snapshot, error) {
				data := dict{}
				for policy := range req["dataPolicy"].(dict) {
					policies = append(policies, policy)
					switch policy {
					case "promiseSecondary":
						data = tc.secondary
					case "allResolved":
						data = tc.resolved
					}
				}
				count := int64(min(len(policies), 2))
				return snapshot{revision{"board", count}, []any{dict{"types": tc.types, "data": data}}}, nil
			}
			err := syncText(ctx, request, events, desktop, 100, nil)
			if err == nil || err.Error() != "iPhone notifications stopped" {
				t.Fatalf("sync: %v", err)
			}
			if got := strings.Join(policies, " "); got != tc.policies {
				t.Errorf("policies %q, want %q", got, tc.policies)
			}
			var got []string
			for len(pushed) > 0 {
				got = append(got, <-pushed)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("pushed %q, want %q", got, tc.want)
			}
		})
	}
}

type fakeDesktop struct {
	changes chan struct{}
	text    string
	pushed  chan string
}

func (d fakeDesktop) Watch(context.Context) <-chan struct{}      { return d.changes }
func (d fakeDesktop) Read(context.Context, int) string           { return d.text }
func (d fakeDesktop) Write(_ context.Context, text string) error { d.pushed <- text; return nil }
