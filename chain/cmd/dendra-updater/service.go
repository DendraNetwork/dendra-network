package main

// The service: dendra-updater run, started by systemd and by nothing else. On Linux and in WSL (where
// deploy/install.ps1 turns systemd on) the unit dendra-updater.service runs it as the kit's own user,
// never root. A host without systemd (a pod, WSL without it) is refused with a named cause: the service
// never falls back on another way of running in silence. Each pass takes the kit's lock for itself only;
// between passes the process sleeps until the next hourly check or the time a pending release applies.

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// systemdCause answers why this process is not a systemd service, or "".
func systemdCause() string {
	if !isDir("/run/systemd/system") {
		return "this host does not run systemd (no /run/systemd/system): dendra-updater run is started by systemd only, as dendra-updater.service"
	}
	if os.Getenv("INVOCATION_ID") == "" {
		return "this process was not started by systemd (no INVOCATION_ID): start it with systemctl start dendra-updater, or run one pass with dendra-updater apply"
	}
	return ""
}

func serviceRun(k *kit, stdout io.Writer) int {
	if why := systemdCause(); why != "" {
		fmt.Fprintln(stdout, "[updater] refused: no-systemd: "+why)
		return codeRefused
	}
	if c := selftest(stdout, k, checkVector); c != codeOK {
		fmt.Fprintln(stdout, "[updater] refused: selftest: the service does not run on a binary or a kit that fails its self-test")
		return c
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	for {
		r, o := onePass(k, "service", stdout)
		wake := time.Now().Add(checkEvery)
		if r != nil {
			wake = nextCheck(r.seed, time.Now())
			if o.Key == "pending" && r.doc.Candidate != nil && r.doc.Candidate.ApplyAt.After(time.Now()) && r.doc.Candidate.ApplyAt.Before(wake) {
				wake = r.doc.Candidate.ApplyAt.Add(5 * time.Second)
			}
			if r.doc.NextCheck == nil {
				w := wake.UTC()
				r.doc.NextCheck = &w
				r.st.save(k.own())
			}
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(stdout, "[updater] stopped between two passes.")
			return codeOK
		case <-time.After(time.Until(wake)):
		}
	}
}

const unitTemplate = `[Unit]
Description=Dendra kit updater (signed releases, within bounds)
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
User=%s
ExecStart=%s run --kit %s
Restart=always
RestartSec=600
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`

func printUnit(w io.Writer, user, binary, kitDir string) {
	fmt.Fprintf(w, unitTemplate, user, binary, kitDir)
}
