package custosdoor

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// v18 covers the client side of the attributed MCP-PREAUTH bridge:
// wire format, tail-less back-compat, client-side guards, and the
// one-shot downgrade retry against a pre-v18 custosd.

func TestV18_PreAuthWireFormat(t *testing.T) {
	cases := []struct {
		name string
		call func(ctx context.Context, c *Client) error
		want string
	}{
		{
			name: "plain_tailless",
			call: func(ctx context.Context, c *Client) error {
				return c.PreAuth(ctx, "mail", "send", "web")
			},
			want: "MCP-PREAUTH mail send web",
		},
		{
			name: "zero_attr_matches_tailless",
			call: func(ctx context.Context, c *Client) error {
				return c.PreAuthAttributed(ctx, "mail", "send", ViaDevice, Attribution{})
			},
			want: "MCP-PREAUTH mail send device",
		},
		{
			name: "device_full_tail",
			call: func(ctx context.Context, c *Client) error {
				return c.PreAuthAttributed(ctx, "mail", "send", ViaDevice, Attribution{
					DeviceID:    "phone-1",
					DisplayName: "Pocket Phone",
					UserAgent:   "Ignored/Must-Not-Appear",
				})
			},
			want: "MCP-PREAUTH mail send device dev phone-1 dn " + b64u("Pocket Phone"),
		},
		{
			name: "device_id_only_no_dn",
			call: func(ctx context.Context, c *Client) error {
				return c.PreAuthAttributed(ctx, "mail", "send", ViaDevice, Attribution{DeviceID: "phone-1"})
			},
			want: "MCP-PREAUTH mail send device dev phone-1",
		},
		{
			name: "attr_ignored_on_web",
			call: func(ctx context.Context, c *Client) error {
				return c.PreAuthAttributed(ctx, "mail", "send", ViaWeb, Attribution{
					DeviceID:    "phone-1",
					DisplayName: "Ignored",
				})
			},
			want: "MCP-PREAUTH mail send web",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := start(t, testToken)
			h.run(t)
			fc := h.up(t, "[]")

			done := make(chan error, 1)
			go func() { done <- tc.call(context.Background(), h.c) }()

			got := fc.recv(t)
			if got != tc.want {
				t.Fatalf("wire verb = %q, want %q", got, tc.want)
			}
			fc.send("OK")
			if err := <-done; err != nil {
				t.Fatalf("PreAuth = %v, want nil", err)
			}
		})
	}
}

func TestV18_PreAuthRejectsBadDeviceIDBeforeWrite(t *testing.T) {
	h := start(t, testToken)
	h.run(t)
	h.up(t, "[]")

	for _, badID := range []string{"BAD_UPPER", "-leading", "foo\nMCP-PREAUTH x y web", strings.Repeat("a", 33)} {
		if err := h.c.PreAuthAttributed(context.Background(), "mail", "send", ViaDevice,
			Attribution{DeviceID: badID}); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("bad DeviceID %q -> err=%v, want ErrBadRequest", badID, err)
		}
	}
}

func TestV18_PreAuthClientSideSanitizeAndCap(t *testing.T) {
	h := start(t, testToken)
	h.run(t)
	fc := h.up(t, "[]")

	longDN := "A\x00\r\n\u202e" + strings.Repeat("b", 100)

	done := make(chan error, 1)
	go func() {
		done <- h.c.PreAuthAttributed(context.Background(), "mail", "send", ViaDevice,
			Attribution{DeviceID: "phone-1", DisplayName: longDN})
	}()
	got := fc.recv(t)
	want := "MCP-PREAUTH mail send device dev phone-1 dn " + b64u("A"+strings.Repeat("b", clientDisplayNameCap-1))
	if got != want {
		t.Fatalf("sanitized/capped verb = %q, want %q", got, want)
	}
	fc.send("OK")
	if err := <-done; err != nil {
		t.Fatalf("PreAuthAttributed: %v", err)
	}
}

func TestV18_PreAuthDowngradeRetryOnBadRequest(t *testing.T) {
	h := start(t, testToken)
	h.run(t)
	fc := h.up(t, "[]")

	done := make(chan error, 1)
	go func() {
		done <- h.c.PreAuthAttributed(context.Background(), "mail", "send", ViaDevice,
			Attribution{DeviceID: "phone-1", DisplayName: "Pocket Phone"})
	}()

	if got := fc.recv(t); !strings.HasPrefix(got, "MCP-PREAUTH mail send device dev phone-1") {
		t.Fatalf("first verb = %q, want tailed preauth", got)
	}
	fc.send("ERR bad_request") // pre-v18 custosd: verb refused, nothing recorded

	if got := fc.recv(t); got != "MCP-PREAUTH mail send device" {
		t.Fatalf("retry verb = %q, want tail-less preauth", got)
	}
	fc.send("OK")
	if err := <-done; err != nil {
		t.Fatalf("downgrade retry = %v, want nil", err)
	}
}

func TestV18_PreAuthNoRetryOnOtherErrors(t *testing.T) {
	h := start(t, testToken)
	h.run(t)
	fc := h.up(t, "[]")

	done := make(chan error, 1)
	go func() {
		done <- h.c.PreAuthAttributed(context.Background(), "mail", "send", ViaDevice,
			Attribution{DeviceID: "phone-1"})
	}()
	if got := fc.recv(t); !strings.HasPrefix(got, "MCP-PREAUTH mail send device dev") {
		t.Fatalf("verb = %q, want tailed preauth", got)
	}
	fc.send("ERR locked")
	if err := <-done; !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}

	// The session must still serve a following bridge (no stray ack
	// poisoning, no double-send): exactly one verb on the wire again.
	done2 := make(chan error, 1)
	go func() {
		done2 <- h.c.PreAuth(context.Background(), "mail", "recv", "web")
	}()
	if got := fc.recv(t); got != "MCP-PREAUTH mail recv web" {
		t.Fatalf("follow-up verb = %q, want MCP-PREAUTH mail recv web", got)
	}
	fc.send("OK")
	if err := <-done2; err != nil {
		t.Fatalf("follow-up PreAuth = %v, want nil", err)
	}
}
