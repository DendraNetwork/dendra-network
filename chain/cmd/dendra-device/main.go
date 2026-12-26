// Command dendra-device asks the Dendra network one question, end to end, from this device: it
// finds the network and its price by itself, seals the question to the key a miner anchored on
// chain, pays from a key held locally under a passphrase, and opens and checks the answer.
//
//	dendra-device init                       make the device key (24 words shown once, key file sealed)
//	dendra-device address                    print the address to fund
//	dendra-device price [flags] [prompt]     the price of a question; reads the network, spends nothing
//	dendra-device ask --max-dndr N [flags]   ask one question, never above the bound; the question
//	                                         is read from standard input (or --prompt-file FILE)
//
// The network is named (--network mainnet|testnet) or given by the address of its network-info
// file (--info-url); nothing else is configured. The prompt is read from standard input or a file,
// where no other user of the machine can see it; given as an argument it would show in the process
// list, which is allowed only with a warning.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

// env is what the command reads from outside, so that a test can run it whole.
type env struct {
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
	getenv     func(string) string
	configDir  func() (string, error)
	now        func() time.Time
	httpClient *http.Client
	// isTerminal says whether standard input and output are a terminal: where the 24 words may be shown.
	isTerminal     func() bool
	stdinTerminal  func() bool
	stdoutTerminal func() bool
	// readSecret reads a line without echo from the terminal.
	readSecret func(prompt string) (string, error)
}

func realEnv() *env {
	stdinIsTerminal := func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
	stdoutIsTerminal := func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }
	return &env{
		configDir: os.UserConfigDir, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv, now: time.Now,
		httpClient:     newHTTPClient(),
		stdinTerminal:  stdinIsTerminal,
		stdoutTerminal: stdoutIsTerminal,
		isTerminal:     func() bool { return stdinIsTerminal() && stdoutIsTerminal() },
		readSecret: func(prompt string) (string, error) {
			if !stdinIsTerminal() {
				return "", errors.New("no terminal to type the passphrase on: use --passphrase-file")
			}
			fmt.Fprint(os.Stderr, prompt)
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			return string(b), err
		},
	}
}

func main() { os.Exit(run(os.Args[1:], realEnv())) }

const usage = `usage: dendra-device <init|import|address|price|ask|settle> [flags]
  init      make the device key
  import    recover a key from 24 words on the terminal or standard input
  settle    settle [flags] <job-id> resumes a verified answer within its original budget
  address   print the address to fund
  price     the price of a question, nothing spent
  ask       ask one question, read from standard input or a file (never shown in the process list):
              echo "your question" | dendra-device ask --max-dndr 0.5
              dendra-device ask --max-dndr 0.5 --prompt-file question.txt
            a question given as an argument is visible to every user of this machine in the process list
`

func run(args []string, e *env) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "init", "import":
		err = cmdKey(args[0], args[1:], e)
	case "address":
		err = cmdAddress(args[1:], e)
	case "price":
		err = cmdPrice(args[1:], e)
	case "settle":
		err = cmdSettle(args[1:], e)
	case "ask":
		err = cmdAsk(args[1:], e)
	case "help", "-h", "--help":
		fmt.Fprint(e.stdout, usage)
		return 0
	default:
		fmt.Fprint(e.stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(e.stderr, "dendra-device:", safeText(err.Error()))
		return 1
	}
	return 0
}

// common holds the flags every verb shares.
type common struct {
	home, network, infoURL, passFile string
}

func (c *common) bind(fs *flag.FlagSet, withNetwork bool) {
	fs.StringVar(&c.home, "home", "", "directory of the device's key and journal (default: DENDRA_DEVICE_HOME, else the user config directory)")
	fs.StringVar(&c.passFile, "passphrase-file", "", "read the key passphrase from this file instead of the terminal")
	if withNetwork {
		fs.StringVar(&c.network, "network", "mainnet", "network to use: mainnet or testnet")
		fs.StringVar(&c.infoURL, "info-url", "", "address of a network-info file (https), instead of --network")
	}
}

func (c *common) homeDir(e *env) (string, error) {
	if c.home != "" {
		return c.home, nil
	}
	if h := e.getenv("DENDRA_DEVICE_HOME"); h != "" {
		return h, nil
	}
	base, err := e.configDir()
	if err != nil {
		return "", errors.New("no home for the key: pass --home")
	}
	return filepath.Join(base, "dendra-device"), nil
}

func (c *common) keyPath(e *env) (string, error) {
	h, err := c.homeDir(e)
	if err != nil {
		return "", err
	}
	return filepath.Join(h, "key.json"), nil
}

// passphrase reads the passphrase from the file named, else from the terminal. Never from the
// environment or the command line, where other processes of the user can read it.
func (c *common) passphrase(e *env, prompt string) (string, error) {
	if c.passFile != "" {
		if err := checkPrivateFile(c.passFile); err != nil {
			return "", fmt.Errorf("the passphrase file is refused: %w", err)
		}
		raw, err := os.ReadFile(c.passFile)
		if err != nil {
			return "", fmt.Errorf("the passphrase file cannot be read: %w", err)
		}
		return strings.TrimRight(string(raw), "\r\n"), nil
	}
	return e.readSecret(prompt)
}

func cmdKey(command string, args []string, e *env) error {
	recovering := command == "import"
	var c common
	var noPhrase bool
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	c.bind(fs, false)
	if recovering {
		fs.SetOutput(io.Discard)
		noPhrase = true
	} else {
		fs.BoolVar(&noPhrase, "no-phrase", false, "do not show the 24 words (the key then cannot be recovered if its file is lost)")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		if recovering {
			return errors.New("give only import options and read the words from standard input")
		}
		if err != nil {
			return err
		}
		return errors.New("init takes no positional arguments")
	}
	path, err := c.keyPath(e)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists: a key is never overwritten", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !noPhrase && !e.isTerminal() {
		return errors.New("the 24 words are shown on an interactive terminal only, never through a pipe or a file: " +
			"run this in a terminal, or pass --no-phrase and keep the key file backed up")
	}
	pass, err := c.passphrase(e, "New passphrase (at least 12 characters): ")
	if err != nil {
		return err
	}
	if c.passFile == "" {
		again, err := e.readSecret("Again: ")
		if err != nil {
			return err
		}
		if again != pass {
			return errors.New("the two passphrases differ")
		}
	}
	var phrase string
	if recovering {
		phrase, err = recoveryWords(e)
	} else {
		phrase, err = newPhrase()
	}
	if err != nil {
		return err
	}
	key, err := keyFromPhrase(phrase)
	if err != nil {
		return err
	}
	defer clearKey(key)
	addr, err := writeKeyFile(path, key, pass)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "key written to %s\naddress: %s\n", path, addr)
	if !noPhrase {
		fmt.Fprintf(e.stdout, "\nThe 24 words below recover this key; they are shown once. Write them down and keep them offline:\n\n%s\n\n", phrase)
	}
	return nil
}

// openKey opens the key file with the passphrase.
func (c *common) openKey(e *env) (*device, error) {
	path, err := c.keyPath(e)
	if err != nil {
		return nil, err
	}
	pass, err := c.passphrase(e, "Passphrase: ")
	if err != nil {
		return nil, err
	}
	key, addr, err := readKeyFile(path, pass)
	if err != nil {
		return nil, err
	}
	h := filepath.Dir(path)
	return &device{key: key, addr: addr, journal: &journal{path: filepath.Join(h, "journal.log"), now: e.now}}, nil
}

func cmdAddress(args []string, e *env) error {
	var c common
	fs := flag.NewFlagSet("address", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	c.bind(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := c.openKey(e)
	if err != nil {
		return err
	}
	defer clearKey(d.key)
	fmt.Fprintln(e.stdout, d.addr)
	return nil
}

// questionFlags are the flags of a question, shared by price and ask.
type questionFlags struct {
	common
	model      string
	maxTokens  int64
	maxDNDR    string
	feeDNDR    string
	k          int
	gasPrice   string
	timeout    time.Duration
	raw        bool
	promptFile string
}

func (q *questionFlags) bind(fs *flag.FlagSet) {
	q.common.bind(fs, true)
	fs.StringVar(&q.model, "model", "", "registered model id (needed only when several are in force)")
	fs.Int64Var(&q.maxTokens, "max-tokens", defaultMaxTokens, "cap on the answer's length, in tokens")
	fs.StringVar(&q.maxDNDR, "max-dndr", "", "the most this question may cost, fees included, in DNDR (required to ask)")
	fs.StringVar(&q.feeDNDR, "fee-dndr", "", "escrow in DNDR, only where the chain publishes no model price")
	fs.IntVar(&q.k, "committee-k", defaultCommitteeK, "committee size when the chain is not optimistic")
	fs.StringVar(&q.gasPrice, "gas-price", "", "gas price override, e.g. 0.0025udndr (default: the node's minimum)")
	fs.DurationVar(&q.timeout, "timeout", 10*time.Minute, "overall time allowed")
	fs.StringVar(&q.promptFile, "prompt-file", "", "read the question from this file (standard input otherwise)")
	fs.BoolVar(&q.raw, "raw", false, "print the answer exactly as received (control characters included)")
}

func (q *questionFlags) options(prompt string) (options, error) {
	o := defaultOptions()
	o.Prompt, o.Model, o.MaxTokens, o.CommitteeK, o.GasPrice, o.RawOutput = prompt, q.model, q.maxTokens, q.k, q.gasPrice, q.raw
	var err error
	if q.maxDNDR != "" {
		if o.MaxCost, err = parseDNDR(q.maxDNDR); err != nil {
			return o, fmt.Errorf("--max-dndr: %w", err)
		}
	}
	if q.feeDNDR != "" {
		if o.Fee, err = parseDNDR(q.feeDNDR); err != nil {
			return o, fmt.Errorf("--fee-dndr: %w", err)
		}
	}
	return o, nil
}

// maxPromptBytes bounds the question read from standard input or a file.
const maxPromptBytes = 1 << 20

// promptOf is the question: a file, or standard input, or, with a warning, the arguments joined
// (they are visible to every user of the machine in the process list, which is why the help shows
// the other two).
func promptOf(fs *flag.FlagSet, e *env, file string) (string, error) {
	var src io.Reader
	switch {
	case file != "" && fs.NArg() > 0:
		return "", errors.New("give the question as a file or as an argument, not both")
	case file != "":
		f, err := os.Open(file)
		if err != nil {
			return "", fmt.Errorf("the question file cannot be read: %w", err)
		}
		defer f.Close()
		src = f
	case fs.NArg() > 0:
		fmt.Fprintln(e.stderr, "note: a question given as an argument is visible to every user of this machine in the process list; "+
			"prefer standard input or --prompt-file")
		return strings.Join(fs.Args(), " "), nil
	default:
		src = e.stdin
	}
	raw, err := io.ReadAll(io.LimitReader(src, maxPromptBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxPromptBytes {
		return "", fmt.Errorf("the question is over %d bytes", maxPromptBytes)
	}
	return strings.TrimSpace(string(raw)), nil
}

// connect discovers the network and builds the services of a device.
func (q *questionFlags) connect(ctx context.Context, e *env, d *device) error {
	u, err := infoURLFor(q.network, q.infoURL)
	if err != nil {
		return err
	}
	n, err := discover(ctx, e.httpClient, u)
	if err != nil {
		return err
	}
	d.net = n
	d.node = &node{base: n.RESTBase, http: e.httpClient}
	d.relay = &relay{base: n.RelayBase, http: e.httpClient}
	d.logf = func(f string, a ...any) { fmt.Fprintf(e.stderr, f+"\n", a...) }
	return nil
}

func printQuote(w io.Writer, q *quote) {
	fmt.Fprintf(w, "network:        %s\n", q.ChainID)
	if q.Model != "" {
		fmt.Fprintf(w, "model:          %s\n", q.Model)
	}
	fmt.Fprintf(w, "committee:      %d member(s)%s\n", q.K, map[bool]string{true: ", optimistic settlement"}[q.Optimistic])
	fmt.Fprintf(w, "question:       about %d token(s) in, up to %d out\n", q.InTokens, q.OutTokens)
	fmt.Fprintf(w, "escrow:         %s (registry price %s, relay request price %s)\n",
		formatDNDR(q.Escrow), formatDNDR(q.RegistryFee), formatDNDR(q.RelayPrice))
	fmt.Fprintln(w, "the escrow is paid to the committee at settlement; two transaction fees come on top")
}

func cmdPrice(args []string, e *env) error {
	var q questionFlags
	fs := flag.NewFlagSet("price", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	q.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	prompt := strings.Join(fs.Args(), " ")
	if prompt == "" {
		prompt = "?" // a price needs a size; the smallest question stands for the floor
	}
	o, err := q.options(prompt)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
	defer cancel()
	d := &device{}
	if err := q.connect(ctx, e, d); err != nil {
		return err
	}
	quote, err := d.quoteOnly(ctx, o)
	if err != nil {
		return err
	}
	printQuote(e.stdout, quote)
	return nil
}

func cmdAsk(args []string, e *env) error {
	var q questionFlags
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	q.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	prompt, err := promptOf(fs, e, q.promptFile)
	if err != nil {
		return err
	}
	o, err := q.options(prompt)
	if err != nil {
		return err
	}
	if o.MaxCost == 0 {
		return errors.New("name what the question may cost with --max-dndr: nothing is spent without a bound")
	}
	ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
	defer cancel()
	d, err := q.common.openKey(e)
	if err != nil {
		return err
	}
	defer clearKey(d.key)
	unlock, err := e.lockAccount(d.addr, d.journal.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := q.connect(ctx, e, d); err != nil {
		return err
	}
	d.answer = func(answer string) error { return printAnswer(e.stdout, answer, o.RawOutput) }
	d.answerOnTerminal = e.stdoutTerminal != nil && e.stdoutTerminal()
	// A closed stdout pipe must return a write error so ask can settle the saved answer.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	out, err := d.ask(ctx, o)
	if out != nil {
		report(e.stderr, out)
	}
	return err
}

func report(w io.Writer, o *outcome) {
	if o.JobID != "" {
		fmt.Fprintf(w, "job:        %s\n", o.JobID)
	}
	if len(o.Verified) > 0 {
		fmt.Fprintf(w, "verified:   %d of %d committee member(s): answer opened under the miner's anchored key, commitment on chain\n",
			len(o.Verified), len(o.Committee))
	}
	if len(o.OtherWords) > 0 {
		fmt.Fprintf(w, "warning:    "+otherWords+"\n", strings.Join(o.OtherWords, ", "))
	}
	if o.Escrow > 0 {
		label := "escrowed:   "
		if o.Settled {
			label = "paid:       "
		}
		fmt.Fprintf(w, "%sescrow %s, fees %s (%s)\n", label, formatDNDR(o.Escrow), formatDNDR(o.OpenFee+o.SettleFee), safeText(o.SettleNote))
	}
}
