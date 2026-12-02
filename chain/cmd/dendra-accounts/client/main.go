// Command dendra-workload (built from chain/cmd/dendra-accounts/client) is the project's own client (decision R272 7): from the first block it sends useful work to
// the network, so that the miners have jobs to serve and the first epoch's presence has work behind it.
//
// What it sends: one question at a time, every DENDRA_WORKLOAD_INTERVAL_SECONDS, taken in turn from a fixed list
// of test questions in English (prompts.json), each with a short expected answer. It sends them to a gateway of
// its own in paid mode (dendra/ops/hote/mainnet-host/accounts/workload.yml), which signs the jobs with the project's
// client key and pays the miners as any client does. Each answer is written to a file of the day with whether it
// holds the expected text: a running test of the network's answers, and data kept for the project.
//
// What stops it, read from the chain and never from its own count: the client key's balance, read before each
// question. Three stops, each a setting whose default is the owner's decision (R276, the constants below):
//   - the floor, DENDRA_WORKLOAD_FLOOR_UDNDR: below it nothing is sent until the key is funded (a line beginning
//     with alert:);
//   - the day's budget, DENDRA_WORKLOAD_DAY_BUDGET_UDNDR: once the day's spend reaches it, the next question goes on
//     the next UTC day;
//   - the total cap, DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR: once the spend of every day together reaches it, nothing is
//     sent again until the owner raises it.
//
// The spend is the fall of the balance between two reads; a rise (a funding, a refund above the day's highest
// balance) is never counted as a negative spend (workload.decide). It also never sends more than maxQuestionsPerDay
// questions a day. A spend can pass a budget by one question at most.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/credfile"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const (
	// minInterval is the shortest pause between two questions the service accepts.
	minInterval = 60 * time.Second
	// maxQuestionsPerDay bounds the questions of one UTC day, whatever the interval.
	maxQuestionsPerDay = 1440
	// maxTokens bounds each answer: a test answer is short.
	maxTokens = 256
	// askTimeout bounds one question, opening, answer and settlement included.
	askTimeout = 10 * time.Minute
	// maxAnswerBytes bounds what is read of the gateway's answer.
	maxAnswerBytes = 1 << 20
)

// The owner's decision of 2026-11-25 (R276), the defaults of the settings of the same name: about 144 questions a
// day, at most 5 DNDR a day, 30 DNDR in all, the key funded with 30 DNDR. The floor is this service's own choice,
// the service key's floor (0.1 DNDR): what is left once the total is nearly spent, never a reserve.
const (
	defaultIntervalSeconds  int64 = 600
	defaultDayBudgetUdndr   int64 = 5000000
	defaultTotalBudgetUdndr int64 = 30000000
	defaultFloorUdndr       int64 = 100000
)

//go:embed prompts.json
var promptsJSON []byte

type prompt struct {
	ID     string `json:"id"`
	Prompt string `json:"prompt"`
	Expect string `json:"expect"`
}

func loadPrompts() ([]prompt, error) {
	var ps []prompt
	if err := json.Unmarshal(promptsJSON, &ps); err != nil {
		return nil, fmt.Errorf("prompts.json: %v", err)
	}
	if len(ps) == 0 {
		return nil, errors.New("prompts.json holds no question")
	}
	seen := map[string]bool{}
	for _, p := range ps {
		if p.ID == "" || p.Prompt == "" || p.Expect == "" || seen[p.ID] {
			return nil, fmt.Errorf("prompts.json: question %q is incomplete or repeated", p.ID)
		}
		seen[p.ID] = true
	}
	return ps, nil
}

type config struct {
	gateway   string
	apiKey    string
	address   string
	rest      string
	interval  time.Duration
	dayBudget int64
	total     int64
	floor     int64
	dataDir   string
	model     string
}

func loadConfig(env func(string) string) (config, error) {
	var c config
	need := func(name string) (string, error) {
		v := strings.TrimSpace(env(name))
		if v == "" {
			return "", fmt.Errorf("%s is required", name)
		}
		return v, nil
	}
	// whole reads a whole number above zero; an empty value takes the owner's decision (R276), never a zero.
	whole := func(name string, byDefault int64) (int64, error) {
		v := strings.TrimSpace(env(name))
		if v == "" {
			return byDefault, nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("%s=%q is not a whole number above zero", name, v)
		}
		return n, nil
	}
	var err error
	for _, name := range []string{"DENDRA_WORKLOAD_GATEWAY", "DENDRA_WORKLOAD_REST"} {
		v, err := need(name)
		if err != nil {
			return c, err
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return c, fmt.Errorf("%s=%q is not an http URL", name, v)
		}
		if name == "DENDRA_WORKLOAD_GATEWAY" {
			c.gateway = strings.TrimRight(v, "/")
		} else {
			c.rest = strings.TrimRight(v, "/")
		}
	}
	key, set, err := credfile.Read(env, "DENDRA_WORKLOAD_API_KEY")
	if err != nil {
		return c, err
	}
	if !set {
		return c, errors.New("DENDRA_WORKLOAD_API_KEY_FILE is required: the gateway's key is a file, never an environment variable")
	}
	c.apiKey = key
	if c.address, err = need("DENDRA_WORKLOAD_ADDRESS"); err != nil {
		return c, err
	}
	if hrp, data, err := bech32.DecodeAndConvert(c.address); err != nil || hrp != "dendra" || len(data) != 20 {
		return c, fmt.Errorf("DENDRA_WORKLOAD_ADDRESS=%q is not an account address", c.address)
	}
	secs, err := whole("DENDRA_WORKLOAD_INTERVAL_SECONDS", defaultIntervalSeconds)
	if err != nil {
		return c, err
	}
	if c.interval = time.Duration(secs) * time.Second; c.interval < minInterval {
		return c, fmt.Errorf("DENDRA_WORKLOAD_INTERVAL_SECONDS=%d is below %d", secs, int(minInterval.Seconds()))
	}
	if c.dayBudget, err = whole("DENDRA_WORKLOAD_DAY_BUDGET_UDNDR", defaultDayBudgetUdndr); err != nil {
		return c, err
	}
	if c.total, err = whole("DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR", defaultTotalBudgetUdndr); err != nil {
		return c, err
	}
	if c.dayBudget > c.total {
		return c, fmt.Errorf("DENDRA_WORKLOAD_DAY_BUDGET_UDNDR=%d is above DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR=%d", c.dayBudget, c.total)
	}
	if c.floor, err = whole("DENDRA_WORKLOAD_FLOOR_UDNDR", defaultFloorUdndr); err != nil {
		return c, err
	}
	if c.dataDir, err = need("DENDRA_WORKLOAD_DATA_DIR"); err != nil {
		return c, err
	}
	c.model = strings.TrimSpace(env("DENDRA_WORKLOAD_MODEL"))
	return c, nil
}

// state is what survives a restart. DayStart is the highest balance of the day so far, DayCarried what the day spent
// before a funding raised it, Spent what every closed day spent, Last the balance of the last read.
type state struct {
	Day        string `json:"day"`
	DayStart   int64  `json:"day_start_udndr"`
	DayCarried int64  `json:"day_carried_udndr"`
	Spent      int64  `json:"spent_udndr"`
	Last       int64  `json:"last_udndr"`
	Questions  int    `json:"questions"`
	Next       int    `json:"next"`
}

func fall(from, to int64) int64 {
	if from > to {
		return from - to
	}
	return 0
}

func loadState(path string) (state, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	var s state
	if err := json.Unmarshal(raw, &s); err != nil {
		return state{}, fmt.Errorf("%s is not valid JSON (%v): it is never read as empty", path, err)
	}
	return s, nil
}

func saveState(path string, s state) error {
	raw, _ := json.Marshal(s)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type workload struct {
	cfg     config
	prompts []prompt
	http    *http.Client
	now     func() time.Time
	logf    func(string, ...any)
	said    string
}

// readBalance reads the client key's udndr balance from the node's REST. Anything that is not a whole number is an
// error: an unread balance stops the questions, it is never a zero nor a full key.
func (w *workload) readBalance(ctx context.Context) (int64, error) {
	u := w.cfg.rest + "/cosmos/bank/v1beta1/balances/" + w.cfg.address + "/by_denom?denom=udndr"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the balance cannot be read: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("the balance answer is HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Balance *struct {
			Denom  string `json:"denom"`
			Amount string `json:"amount"`
		} `json:"balance"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.Balance == nil || doc.Balance.Denom != "udndr" {
		return 0, errors.New("the balance answer holds no udndr balance")
	}
	n, ok := new(big.Int).SetString(doc.Balance.Amount, 10)
	if !ok || n.Sign() < 0 || !n.IsInt64() {
		return 0, fmt.Errorf("the balance %q is not a whole number of udndr", doc.Balance.Amount)
	}
	return n.Int64(), nil
}

// decide says whether a question may go now, and why not. It updates the day in the state.
func (w *workload) decide(s *state, bal int64) string {
	day := w.now().UTC().Format("2006-01-02")
	if s.Day != day {
		if s.Day != "" {
			// The day that closes adds what it spent up to its last read.
			s.Spent += s.DayCarried + fall(s.DayStart, s.Last)
		}
		*s = state{Day: day, DayStart: bal, Spent: s.Spent, Last: bal, Next: s.Next}
	}
	if bal > s.DayStart {
		// A funding during the day: what the day spent up to the last read is carried, and the day counts on from the
		// higher balance, so a funding never forgives a spend nor grows the day's budget.
		s.DayCarried += fall(s.DayStart, s.Last)
		s.DayStart = bal
	}
	s.Last = bal
	daySpent := s.DayCarried + s.DayStart - bal
	switch {
	case bal < w.cfg.floor:
		return fmt.Sprintf("alert: the client key %s holds %s, below its floor of %s: no question is sent until it is funded",
			w.cfg.address, dndr(bal), dndr(w.cfg.floor))
	case s.Spent+daySpent >= w.cfg.total:
		return fmt.Sprintf("alert: the total budget of %s is spent (%s): no question is sent until the owner raises DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR",
			dndr(w.cfg.total), dndr(s.Spent+daySpent))
	case daySpent >= w.cfg.dayBudget:
		return fmt.Sprintf("the day's budget of %s is spent (%s): the next question goes on the next UTC day",
			dndr(w.cfg.dayBudget), dndr(daySpent))
	case s.Questions >= maxQuestionsPerDay:
		return fmt.Sprintf("the day's %d questions are sent", maxQuestionsPerDay)
	}
	return ""
}

type answerLine struct {
	Time     string `json:"time"`
	ID       string `json:"id"`
	Model    string `json:"model,omitempty"`
	Answer   string `json:"answer,omitempty"`
	Expect   string `json:"expect"`
	Match    bool   `json:"match"`
	Error    string `json:"error,omitempty"`
	JobID    string `json:"job_id,omitempty"`
	MinerID  string `json:"miner_id,omitempty"`
	CostUdnr *int64 `json:"cost_udndr,omitempty"`
}

// ask sends one question to the gateway and returns the line written for it.
func (w *workload) ask(ctx context.Context, p prompt) answerLine {
	line := answerLine{Time: w.now().UTC().Format(time.RFC3339), ID: p.ID, Expect: p.Expect}
	body := map[string]any{"messages": []map[string]string{{"role": "user", "content": p.Prompt}}, "max_tokens": maxTokens}
	if w.cfg.model != "" {
		body["model"] = w.cfg.model
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.gateway+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		line.Error = err.Error()
		return line
	}
	req.Header.Set("Authorization", "Bearer "+w.cfg.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.http.Do(req)
	if err != nil {
		line.Error = "the gateway did not answer: " + strings.ReplaceAll(err.Error(), w.cfg.apiKey, "<key>")
		return line
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	var doc struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Dendra *struct {
			JobID     string  `json:"job_id"`
			MinerID   *string `json:"miner_id"`
			CostUdndr *int64  `json:"cost_udndr"`
		} `json:"dendra"`
		Error any `json:"error"`
	}
	if json.Unmarshal(out, &doc) != nil {
		line.Error = fmt.Sprintf("HTTP %d, an answer that is not JSON", resp.StatusCode)
		return line
	}
	if resp.StatusCode != http.StatusOK || len(doc.Choices) == 0 {
		line.Error = fmt.Sprintf("HTTP %d: %v", resp.StatusCode, doc.Error)
		return line
	}
	line.Model = doc.Model
	line.Answer = doc.Choices[0].Message.Content
	line.Match = strings.Contains(strings.ToLower(line.Answer), strings.ToLower(p.Expect))
	if doc.Dendra != nil {
		line.JobID, line.CostUdnr = doc.Dendra.JobID, doc.Dendra.CostUdndr
		if doc.Dendra.MinerID != nil {
			line.MinerID = *doc.Dendra.MinerID
		}
	}
	return line
}

func (w *workload) record(line answerLine) error {
	day := w.now().UTC().Format("2006-01-02")
	f, err := os.OpenFile(filepath.Join(w.cfg.dataDir, "answers-"+day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, _ := json.Marshal(line)
	_, err = f.Write(append(raw, '\n'))
	return err
}

// step is one turn of the loop: read the balance, decide, and send at most one question. It returns whether a
// question was sent.
func (w *workload) step(ctx context.Context) (bool, error) {
	path := filepath.Join(w.cfg.dataDir, "state.json")
	s, err := loadState(path)
	if err != nil {
		return false, err
	}
	bctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	bal, err := w.readBalance(bctx)
	cancel()
	if err != nil {
		w.say("no question: " + err.Error())
		return false, nil
	}
	why := w.decide(&s, bal)
	if why != "" {
		if err := saveState(path, s); err != nil {
			return false, err
		}
		w.say(why)
		return false, nil
	}
	p := w.prompts[s.Next%len(w.prompts)]
	s.Next = (s.Next + 1) % len(w.prompts)
	s.Questions++
	// Counted before it is sent: a crash in the middle of a question counts it, never sends one more.
	if err := saveState(path, s); err != nil {
		return false, err
	}
	actx, cancel := context.WithTimeout(ctx, askTimeout)
	line := w.ask(actx, p)
	cancel()
	if err := w.record(line); err != nil {
		w.logf("the answer of %s cannot be written: %v", p.ID, err)
	}
	if line.Error != "" {
		w.logf("question %s: %s", p.ID, line.Error)
	} else {
		w.logf("question %s answered (match %v, job %s)", p.ID, line.Match, line.JobID)
	}
	w.said = ""
	return true, nil
}

// say logs a reason once, and again only when it changes.
func (w *workload) say(why string) {
	if why != w.said {
		w.logf("%s", why)
		w.said = why
	}
}

func main() {
	logger := log.New(os.Stderr, "dendra-workload ", log.LstdFlags|log.LUTC)
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(2)
	}
	ps, err := loadPrompts()
	if err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(2)
	}
	w := &workload{cfg: cfg, prompts: ps, http: &http.Client{Timeout: askTimeout}, now: time.Now, logf: logger.Printf}
	logger.Printf("client key %s, one question every %s, day budget %s, total budget %s, floor %s, at most %d a day, %d questions",
		cfg.address, cfg.interval, dndr(cfg.dayBudget), dndr(cfg.total), dndr(cfg.floor), maxQuestionsPerDay, len(ps))
	for {
		if _, err := w.step(context.Background()); err != nil {
			logger.Printf("stopping: %v", err)
			os.Exit(1)
		}
		time.Sleep(cfg.interval)
	}
}

// dndr writes an amount in DNDR first, the udndr in brackets (the owner's rule): 100000 is "0.1 DNDR (100000 udndr)".
func dndr(udndr int64) string {
	sign := ""
	if udndr < 0 {
		sign, udndr = "-", -udndr
	}
	whole, frac := udndr/1000000, udndr%1000000
	s := strconv.FormatInt(whole, 10)
	if frac != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	return fmt.Sprintf("%s%s DNDR (%d udndr)", sign, s, udndr)
}
