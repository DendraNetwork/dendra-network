package telemetry

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ReportPath   = "/v1/report"
	EnrollPath   = "/v1/enroll"
	CapacityPath = "/v1/capacity"
)

type OperatorProof func(kind string, body []byte) (map[string]string, error)

type Agent struct {
	NodeStatus     func() Payload
	DeliveryStatus func(Report, error)
	Scope          Scope
	Endpoint       string
	Socket         string
	Queue          *Queue
	Authorize      OperatorProof
	Collect        func(context.Context, Kind) Payload
	Log            func(string)
	registryMillis atomic.Int64
	registryAt     atomic.Int64
	stagesRefused  bool          // read and written by the delivery loop only
	updatesRefused bool          // as stagesRefused
	turn           time.Duration // the delivery loop's turn once the queue is delivered; 0: deliveryTurn
}

func Destination(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "https" || (u.Scheme == "http" && ip != nil && ip.IsLoopback())
}

func Client() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (a *Agent) postURL(path string) string {
	if a.Socket != "" {
		return "http://localhost" + path
	}
	return strings.TrimRight(a.Endpoint, "/") + path
}

func (a *Agent) post(ctx context.Context, client *http.Client, path string, body []byte, headers map[string]string, ack *string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.postURL(path), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if ack != nil && resp.StatusCode == http.StatusOK {
		var reply struct {
			Ack string `json:"ack"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1024)).Decode(&reply); err != nil {
			return 0, err
		}
		*ack = reply.Ack
	}
	return resp.StatusCode, nil
}

func (a *Agent) client() *http.Client {
	client := Client()
	if a.Socket != "" {
		client.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", a.Socket)
		}}
	}
	return client
}

func (a *Agent) Deliver(ctx context.Context) error {
	if !Destination(a.Endpoint) {
		return errors.New("invalid telemetry destination")
	}
	client := a.client()
	if a.Socket != "" {
		defer client.CloseIdleConnections()
	}
	return a.Queue.Deliver(ctx, func(ctx context.Context, r Report) (result error) {
		if a.DeliveryStatus != nil {
			defer func() { a.DeliveryStatus(r, result) }()
		}
		if time.Since(time.Unix(r.Measured, 0)) > MaxReportAge {
			return errExpiredReport
		}
		err := a.send(ctx, client, r)
		if !errors.Is(err, errReportRefused) {
			return err
		}
		// Older collectors reject unknown fields. Keep the original reading time
		// and require a signed replacement and its own acknowledgement.
		p, decode := r.Payload()
		if decode != nil {
			return decode
		}
		switch r.Kind {
		case Inventory:
			if p.Inventory.Rig == "" && p.Inventory.Slot == "" {
				return err
			}
			p.Inventory.Rig, p.Inventory.Slot = "", ""
		case Health:
			count := len(p.Metrics)
			p.Metrics = slices.DeleteFunc(p.Metrics, func(m Metric) bool {
				switch m.Name {
				case "model_ready", "rpc_null", "rpc_stale", "rpc_wrong", "selftest_at":
					return true
				}
				return false
			})
			if len(p.Metrics) == count {
				return err
			}
			for i, m := range p.Metrics {
				if m.Name == "engine_ready" {
					p.Metrics[i] = Unavailable(m.Name)
				}
			}
		default:
			return err
		}
		retry, err := a.Queue.sign(r.Scope, r.Kind, time.Unix(r.Measured, 0), time.Duration(r.Window)*time.Second, p, false)
		if err != nil {
			return err
		}
		return a.send(ctx, client, retry)
	})
}

var errReportRefused = errors.New("the collector refused the telemetry report")

func (a *Agent) send(ctx context.Context, client *http.Client, r Report) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	var ack string
	start := time.Now()
	code, err := a.post(ctx, client, ReportPath, body, nil, &ack)
	if err != nil {
		return err
	}
	if (code == http.StatusForbidden || code == http.StatusPreconditionRequired) && a.Authorize != nil {
		if err := Enroll(ctx, a.Endpoint, a.Queue.Enrollment(a.Scope), a.Authorize); err != nil {
			return err
		}

		start = time.Now()
		code, err = a.post(ctx, client, ReportPath, body, nil, &ack)
	}
	if err == nil && code == http.StatusBadRequest {
		return errReportRefused
	}
	digest := r.Fingerprint()
	if err != nil || code != http.StatusOK || ack != hex.EncodeToString(digest[:]) {
		return errors.New("telemetry report was not acknowledged")
	}
	a.registryMillis.Store(time.Since(start).Milliseconds())
	a.registryAt.Store(time.Now().Unix())
	return nil
}

const (
	deliveryTurn     = 15 * time.Second
	judgeStagesEvery = time.Hour
	judgeStagesRetry = 5 * time.Minute
)

// sendJudgeStages sends the judge's counts and returns the delay before the next time. A send that fails loses nothing,
// since the counts add up and the next report repeats them.
func (a *Agent) sendJudgeStages(ctx context.Context) time.Duration {
	return a.sendApart(ctx, JudgeStages, &a.stagesRefused, "the judge's stage counts")
}

// sendKitUpdate sends the state of the kit's updates, at the same pace. The next report repeats it.
func (a *Agent) sendKitUpdate(ctx context.Context) time.Duration {
	return a.sendApart(ctx, KitUpdate, &a.updatesRefused, "the dates of the kit's update visits")
}

// sendApart sends a report of a kind that a collector may not know yet. The queue never holds it: it delivers in order,
// so a collector that refuses this kind would hold back every report behind it.
func (a *Agent) sendApart(ctx context.Context, kind Kind, refused *bool, what string) time.Duration {
	var p Payload
	if kind == NodeSync {
		p = a.NodeStatus()
	} else {
		p = a.Collect(ctx, kind)
	}
	if (kind != NodeSync && p.Judging == nil && p.Updates == nil) || !Destination(a.Endpoint) {
		return judgeStagesEvery
	}
	r, err := a.Queue.Stamp(a.Scope, kind, time.Now(), p)
	if err != nil {
		return judgeStagesRetry
	}
	client := a.client()
	if a.Socket != "" {
		defer client.CloseIdleConnections()
	}
	switch err := a.send(ctx, client, r); {
	case errors.Is(err, errReportRefused):
		if !*refused && a.Log != nil {
			a.Log("the collector does not take " + what + " yet; they stay on this machine and are offered again every hour")
		}
		*refused = true
		return judgeStagesEvery
	case err != nil:
		return judgeStagesRetry
	}
	*refused = false
	if kind == NodeSync && a.Queue.identity.Role == Node {
		return 5 * time.Minute
	}
	return judgeStagesEvery
}

func Enroll(ctx context.Context, target string, e Enrollment, authorize OperatorProof) error {
	if !Destination(target) || !e.Valid() || authorize == nil {
		return errors.New("invalid telemetry enrollment")
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	headers, err := authorize(e.Scope.EnrollmentKind(), raw)
	if err != nil {
		return err
	}
	registration := Agent{Endpoint: target}
	code, err := registration.post(ctx, Client(), EnrollPath, raw, headers, nil)
	if err != nil || code != http.StatusOK {
		return errors.New("telemetry enrollment was refused")
	}
	return nil
}

func jitter(d time.Duration) time.Duration { return d + time.Duration(rand.Int64N(int64(d/5))) }

func (a *Agent) Run(ctx context.Context) {
	if !a.Scope.Valid() || !Destination(a.Endpoint) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	var delivery sync.WaitGroup
	delivery.Go(func() {
		turn, delay := a.turn, time.Second
		if turn == 0 {
			turn = deliveryTurn
		}
		expiredLogged := false
		var stagesAt, updatesAt, nodeAt time.Time
		var nodeRefused bool
		for ctx.Err() == nil {
			err := a.Deliver(ctx)
			switch {
			case errors.Is(err, errExpiredReport):
				if !expiredLogged && a.Log != nil {
					a.Log("expired telemetry reports are retained locally")
				}
				expiredLogged = true
				delay = turn
			case err != nil && ctx.Err() == nil:
				if delay == time.Second && a.Log != nil {
					a.Log("telemetry delivery pending")
				}
				delay = min(3*time.Minute, delay*2)
			default:
				delay = turn
			}
			delivered := ctx.Err() == nil && (err == nil || errors.Is(err, errExpiredReport))
			if a.NodeStatus != nil && delivered && !time.Now().Before(nodeAt) {
				nodeAt = time.Now().Add(jitter(a.sendApart(ctx, NodeSync, &nodeRefused, "the node readings")))
			}
			if a.Queue.identity.Role == Judge && delivered && !time.Now().Before(stagesAt) {
				stagesAt = time.Now().Add(jitter(a.sendJudgeStages(ctx)))
			}
			if a.Queue.identity.Role != Node && delivered && !time.Now().Before(updatesAt) {
				updatesAt = time.Now().Add(jitter(a.sendKitUpdate(ctx)))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(jitter(delay)):
			}
		}
	})
	defer func() { cancel(); delivery.Wait() }()

	heartbeat := time.NewTimer(jitter(55 * time.Second))
	defer heartbeat.Stop()
	measurements := time.NewTicker(5 * time.Minute)
	defer measurements.Stop()
	health := time.NewTicker(time.Hour)
	defer health.Stop()
	var lastInventory []byte
	var inventoryAt time.Time
	collect := func(kind Kind, window time.Duration) {
		at := time.Now()
		p := a.Collect(ctx, kind)
		if kind == Health {
			metric := Unavailable("registry_latency")
			measured := a.registryAt.Load()
			if measured > 0 {
				if at.Sub(time.Unix(measured, 0)) < 5*time.Minute {
					metric = Measured("registry_latency", float64(a.registryMillis.Load()))
				} else {
					metric = State("registry_latency", "stale")
				}
			}
			p.Metrics = append(p.Metrics, metric)
		}
		var encoded []byte
		if kind == Inventory {
			encoded, _ = json.Marshal(p)
			if bytes.Equal(encoded, lastInventory) && at.Sub(inventoryAt) < time.Hour {
				return
			}
		}
		if _, err := a.Queue.Append(a.Scope, kind, at, window, p); err != nil {
			if a.Log != nil {
				switch {
				case errors.Is(err, errQueueFull):
					a.Log("telemetry queue is full; existing reports were kept")
				case errors.Is(err, errQueueDisk):
					a.Log("telemetry queue needs more free disk space")
				default:
					a.Log("telemetry sample could not be queued")
				}
			}
			return
		}
		if kind == Inventory {
			lastInventory, inventoryAt = encoded, at
		}
	}
	collect(Inventory, 0)
	collect(Heartbeat, 0)
	collect(Health, 0)
	lastWindow := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			collect(Heartbeat, 0)
			heartbeat.Reset(jitter(55 * time.Second))
		case now := <-measurements.C:
			collect(Measurements, now.Sub(lastWindow))
			lastWindow = now
			collect(Inventory, 0)
		case <-health.C:
			collect(Health, time.Hour)
		}
	}
}
