//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

// The daily reader sends the verified body on stdin. Exit 3 leaves the retry budget intact.
func ForwardNotice(root string, in io.Reader) int { return forwardNotice(root, in, postAlert) }

func forwardNotice(root string, in io.Reader, send alertSender) int {
	s := server{install: installation{root: root}, access: filepath.Join(root, "app")}
	dest := s.alertURL()
	if dest == "" {
		return 3
	}
	var n struct {
		Serial         int64
		Severity, Text string
	}
	if json.NewDecoder(io.LimitReader(in, 4096)).Decode(&n) != nil || n.Serial <= 0 || n.Text == "" || len(n.Text) > 500 {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	event := alertEvent{ID: "dendra-notice-" + strconv.FormatInt(n.Serial, 10), Check: "project_notice", At: time.Now().Unix(), State: n.Severity, Cause: n.Text}
	if send(ctx, dest, event) != nil {
		return 1
	}
	return 0
}

// noticeReply gives the page's script the current notice, or an empty object. The text is the one the daily reader
// stored after it checked the signature. The serial is a string because it can exceed what a script number holds.
func (s *server) noticeReply(w http.ResponseWriter) {
	reply := map[string]string{}
	if n, ok := status.VerifiedNotice(filepath.Join(s.install.root, "app-public")); ok {
		reply = map[string]string{"serial": strconv.FormatInt(n.Serial, 10), "severity": n.Severity, "text": n.Text}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

// A machine can have no cron entry, or a cron that does not run. The app and cron share one visit a day,
// and the reader itself applies DENDRA_NOTICES.
func (s *server) readNotice() {
	root := s.install.root
	clone, err := readSmall(filepath.Join(s.access, "kit-clone"))
	if err != nil || !filepath.IsAbs(clone) {
		return
	}
	script := filepath.Join(clone, "deploy", "mainnet-miner", "notice.py")
	_ = exec.Command("timeout", "-k", "1", "18", "python3", "-IB", script, root).Run()
}

func (s *server) watchNotices(done <-chan struct{}) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		s.readNotice()
		select {
		case <-done:
			return
		case <-tick.C:
		}
	}
}
