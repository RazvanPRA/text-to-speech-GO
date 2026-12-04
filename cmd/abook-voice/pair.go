package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"rsc.io/qr"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/netguard"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// runPair: abook-voice pair [-host ip] [-port 7878] [-json] [-invert].
// It stores a fresh 6-digit code (hashed, valid 5 minutes, one use) and
// shows it with a QR code of abook://voice-server?host=…&port=…&code=….
// The phone sends the code to POST /v1/pair and gets its device token.
func runPair(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	host := fs.String("host", "", "the address the phone dials (default: hostLanIp / ABV_HOST_LAN_IP)")
	port := fs.Int("port", 7878, "the port the phone dials (the published port)")
	asJSON := fs.Bool("json", false, "print {code, uri, expiresAt} and exit without waiting (scripts)")
	invert := fs.Bool("invert", false, "draw the QR code for a light terminal background")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, st, closeStore, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer closeStore()
	h := *host
	if h == "" {
		h = cfg.HostLANIP
	}
	return pairAction(ctx, st, pairOptions{
		Host: h, Port: *port, JSON: *asJSON, Invert: *invert, Now: time.Now, Poll: time.Second,
	}, out)
}

type pairOptions struct {
	Host   string
	Port   int
	JSON   bool
	Invert bool
	Now    func() time.Time
	Poll   time.Duration
}

type pairJSON struct {
	Code      string    `json:"code"`
	URI       string    `json:"uri"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// pairURI is what the QR code holds. ABook opens it as a deep link. host is
// a percent-encoded IP literal (an IPv6 one is not bracketed).
func pairURI(host string, port int, code string) string {
	return "abook://voice-server?host=" + url.QueryEscape(host) + "&port=" + strconv.Itoa(port) + "&code=" + code
}

func checkPairHost(host string) error {
	if host == "" {
		return errors.New("no address for the phone: set HOST_LAN_IP in .env (ABV_HOST_LAN_IP) or pass -host")
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("-host %q: an IP address is expected (Docker cannot announce a name)", host)
	}
	if a.IsUnspecified() || a.IsLoopback() {
		return fmt.Errorf("-host %s: the phone cannot reach this address; use the PC's LAN IP", host)
	}
	return nil
}

func pairAction(ctx context.Context, st store.DeviceStore, o pairOptions, out io.Writer) error {
	if err := checkPairHost(o.Host); err != nil {
		return err
	}
	if !netguard.Allowed(netip.MustParseAddr(o.Host)) && !o.JSON {
		fmt.Fprintf(out, "warning: %s is not a private address; unless server.allowPublicClients is on, the server refuses clients there\n", o.Host)
	}
	if o.Port < 1 || o.Port > 65535 {
		return fmt.Errorf("-port %d: 1..65535", o.Port)
	}
	code, err := auth.NewPairCode()
	if err != nil {
		return err
	}
	expires := o.Now().Add(auth.PairTTL)
	id, err := st.CreatePairing(ctx, auth.HashCode(code), expires)
	if err != nil {
		return err
	}
	uri := pairURI(o.Host, o.Port, code)
	if o.JSON {
		return json.NewEncoder(out).Encode(pairJSON{Code: code, URI: uri, ExpiresAt: expires.UTC()})
	}
	q, err := qr.Encode(uri, qr.M)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, renderQR(q.Size, q.Black, o.Invert))
	fmt.Fprintf(out, "Pairing code: %s %s\n", code[:3], code[3:])
	fmt.Fprintf(out, "Server: %s:%d\n", o.Host, o.Port)
	fmt.Fprintf(out, "Scan the QR code in ABook, or type the code. It works once and expires at %s.\n", expires.Format("15:04:05"))
	fmt.Fprintln(out, "Waiting for the phone… (Ctrl-C cancels the code)")
	return waitForPairing(ctx, st, id, o, out)
}

func waitForPairing(ctx context.Context, st store.DeviceStore, id string, o pairOptions, out io.Writer) error {
	t := time.NewTicker(o.Poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = st.DeletePairing(dctx, id)
			fmt.Fprintln(out, "Cancelled: the code no longer works.")
			return nil
		case <-t.C:
		}
		p, err := st.GetPairing(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return errors.New("this code was replaced by a newer `pair`")
		case err != nil:
			if ctx.Err() != nil {
				continue // cancelled mid-query: handled above
			}
			return err
		case p.DeviceID != "":
			name := p.DeviceID
			if d, err := st.DeviceByID(ctx, p.DeviceID); err == nil {
				name = d.Name
			}
			fmt.Fprintf(out, "Paired: %s (device %s).\n", name, p.DeviceID)
			return nil
		case p.Failures >= auth.PairMaxFailures:
			return errors.New("too many wrong codes: this code no longer works; run `pair` again")
		case !o.Now().Before(p.ExpiresAt):
			return errors.New("the code expired; run `pair` again")
		}
	}
}

// renderQR draws a QR code with half-block characters, two modules per
// line, inside the 4-module quiet zone. By default light modules are drawn
// as blocks, which reads correctly on a dark terminal.
func renderQR(size int, black func(x, y int) bool, invert bool) string {
	const quiet = 4
	dark := func(x, y int) bool {
		if x < 0 || y < 0 || x >= size || y >= size {
			return false
		}
		return black(x, y)
	}
	ink := func(x, y int) bool { return dark(x, y) == invert } // true: draw a block
	var b strings.Builder
	for y := -quiet; y < size+quiet; y += 2 {
		for x := -quiet; x < size+quiet; x++ {
			top, bottom := ink(x, y), ink(x, y+1)
			switch {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteByte(' ')
			}
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}
