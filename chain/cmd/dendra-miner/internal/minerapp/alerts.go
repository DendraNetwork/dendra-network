//go:build linux

package minerapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const alertSetting = "DENDRA_MINER_ALERT_URL"

// Keep the retry journal within readSmall's bound even on a 64-slot rig.
const maxPendingAlerts = 6

type alertEvent struct {
	ID    string `json:"id"`
	Slot  int    `json:"slot"`
	State string `json:"state"`
	At    int64  `json:"observed_at"`
}

type alertRecord struct {
	Name    string       `json:"name"`
	LastAt  int64        `json:"last_at"`
	Last    string       `json:"last"`
	Pending []alertEvent `json:"pending,omitempty"`
}

type alertBook struct {
	Destination string                 `json:"destination"`
	Slots       map[string]alertRecord `json:"slots"`
}

func validAlertURL(raw string) bool {
	u, err := url.Parse(raw)
	if len(raw) > 700 || err != nil || u.Scheme != "https" || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(raw, " \t\r\n#") {
		return false
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return allowedAlertIP(ip)
	}
	name := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return name != "localhost" && !strings.HasSuffix(name, ".localhost")
}

func allowedAlertIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	switch ip.String() {
	case "fd00:ec2::254", "fd20:ce::254", "100.100.100.200":
		return false
	}
	return ip.IsGlobalUnicast()
}

func alertDialer() *net.Dialer {
	return &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		// The dialer calls Control with each resolved address before connecting.
		peer, err := netip.ParseAddrPort(address)
		if err != nil || !allowedAlertIP(peer.Addr()) {
			return errors.New("the webhook resolved to a prohibited address")
		}
		return nil
	}}
}

func (s *server) alertURL() string {
	dest := settings(filepath.Join(s.access, "alerts.env"))[alertSetting]
	if validAlertURL(dest) {
		return dest
	}
	return ""
}

func (s *server) setAlerts(raw *string) (string, error) {
	if raw == nil || (*raw != "" && !validAlertURL(*raw)) {
		return "", errors.New("enter an HTTPS webhook address or clear the field to turn alerts off")
	}
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	if err := atomicFile(filepath.Join(s.access, "alerts.env"), []byte(alertSetting+"="+*raw+"\n"), 0600); err != nil {
		return "", errors.New("the private alert setting could not be saved")
	}
	s.alertFailed.Store(false)
	if *raw == "" {
		return "Alerts are off.", nil
	}
	return "Webhook configured.", nil
}

func (i *installation) healthState(ctx context.Context, t target, now time.Time) (string, int64) {
	switch t.State {
	case "exited", "dead":
		return "failed", now.Unix()
	case "running":
	default:
		return "", 0
	}
	d := i.doc(ctx, t.CID, minerBin, "status", "--json")
	id := word(value(d, "blocks", "identity", "id"))
	stamp, err := time.Parse(time.RFC3339Nano, value(d, "written_at"))
	if id == "" || err != nil || value(d, "schema") != "1" || now.Sub(stamp) > 90*time.Second || stamp.Sub(now) > 15*time.Second {
		return "", 0
	}
	h := i.doc(ctx, t.CID, minerBin, "status", "--hourly")
	if h["miner_id"] != id || !recent(value(h, "generated_epoch"), now, 2*time.Hour) {
		return "", 0
	}
	at, _ := strconv.ParseInt(value(h, "generated_epoch"), 10, 64)
	if value(h, "rc") == "1" && h["ALERT"] == true {
		return "failed", at
	}
	if value(h, "rc") == "0" && h["ALERT"] == false {
		return "healthy", at
	}
	return "", 0
}

type alertSender func(context.Context, string, alertEvent) error

func (s *server) checkAlerts(ctx context.Context, send alertSender) {
	dest := s.alertURL()
	if dest == "" {
		return
	}
	cards, err := s.install.cards()
	if err != nil {
		return
	}
	failed := false
	for range cards {
		if ctx.Err() != nil {
			break
		}
		slot := s.alertNext % len(cards)
		s.alertNext = (slot + 1) % len(cards)
		t, err := s.install.target(ctx, slot)
		if err != nil {
			continue
		}
		state, at := s.install.healthState(ctx, t, time.Now())
		s.alertMu.Lock()
		if s.alertURL() != dest {
			s.alertMu.Unlock()
			return
		}
		err = s.recordAlert(ctx, dest, t, state, at, send)
		s.alertMu.Unlock()
		failed = failed || err != nil
	}
	s.alertMu.Lock()
	defer s.alertMu.Unlock()
	if s.alertURL() == dest {
		s.alertFailed.Store(failed)
	}
}

func (s *server) recordAlert(ctx context.Context, dest string, t target, state string, at int64, send alertSender) error {
	path := filepath.Join(s.access, "alert-state.json")
	hash := sha256.Sum256([]byte(dest))
	digest := hex.EncodeToString(hash[:])
	book := alertBook{Destination: digest, Slots: map[string]alertRecord{}}
	if raw, err := readSmall(path); err == nil {
		if json.Unmarshal([]byte(raw), &book) != nil || book.Slots == nil {
			return errors.New("the previous alert state is unreadable")
		}
		if book.Destination != digest {
			book = alertBook{Destination: digest, Slots: map[string]alertRecord{}}
		}
	} else if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("the previous alert state is unreadable")
	}
	key := strconv.Itoa(t.Slot)
	rec := book.Slots[key]
	if rec.Name != t.Name {
		rec = alertRecord{Name: t.Name}
	}
	save := func() error {
		book.Slots[key] = rec
		data, err := json.Marshal(book)
		if err != nil {
			return err
		}
		return atomicFile(path, data, 0600)
	}
	for _, pending := range rec.Pending {
		if !cidRE.MatchString(pending.ID) || pending.Slot != t.Slot || pending.At <= 0 ||
			pending.At > rec.LastAt || (pending.State != "healthy" && pending.State != "failed") {
			return errors.New("the pending alert is unreadable")
		}
	}
	deliver := func() error {
		if err := send(ctx, dest, rec.Pending[0]); err != nil {
			return err
		}
		rec.Pending = rec.Pending[1:]
		return save()
	}
	flush := func() error {
		for len(rec.Pending) > 0 {
			if err := deliver(); err != nil {
				return err
			}
		}
		return nil
	}
	if state == "" || state == rec.Last || at <= rec.LastAt {
		return flush()
	}
	if len(rec.Pending) >= maxPendingAlerts {
		if err := flush(); err != nil {
			return err
		}
	}
	if rec.Last != "" || state == "failed" {
		rec.Pending = append(rec.Pending, alertEvent{ID: random(), Slot: t.Slot, State: state, At: at})
	}
	rec.Last, rec.LastAt = state, at
	if err := save(); err != nil {
		return err
	}
	return flush()
}

func postAlert(ctx context.Context, dest string, event alertEvent) error {
	if !validAlertURL(dest) {
		return errors.New("the webhook address is invalid")
	}
	message := "The miner health check found a problem. Open the miner app to see what to do."
	if event.State == "healthy" {
		message = "The miner health check passed again."
	}
	body, err := json.Marshal(struct {
		alertEvent
		Message string `json:"message"`
	}{event, message})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dest, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", event.ID)
	// Dial directly so a proxy cannot select an unchecked address.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = alertDialer().DialContext
	client := wire.NetworkClient(8*time.Second, transport)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("the webhook refused the alert")
	}
	return nil
}

func (s *server) watchAlerts(done <-chan struct{}) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
			s.checkAlerts(ctx, postAlert)
			cancel()
		}
	}
}
