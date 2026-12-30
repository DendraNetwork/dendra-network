// Command dendra-updater keeps a miner kit on the newest release it may run, within bounds (G69): the
// kit part of the one update tool for the kit and the models. It replaces, once proved equivalent by its
// bench, deploy/mainnet-miner/kit_update.sh and its daily cron line, whose every refusal it keeps, and
// adds what that script lacked: a threshold of signatures of distinct keys for a release applied with no
// hand on the machine (one at the launch, trust.go::minSigners), a delay counted from the first sight and a spread per machine (an urgent release, so
// marked in its signed statement, applies within the hour), the newest signed tag followed when a higher
// one is refused, signed revocations, a service with a switch, a journal, a rollback and a self-test.
// It never applies a release of another epoch: a higher one is staged for the halt.
//
// Usage:
//
//	dendra-updater [--kit DIR] plan          the plan; nothing moves
//	dendra-updater [--kit DIR] apply         one pass now
//	dendra-updater [--kit DIR] run           the service (started by systemd only)
//	dendra-updater [--kit DIR] status [--json]
//	dendra-updater [--kit DIR] on | off      the switch, DENDRA_AUTO_UPDATE in the kit's .env
//	dendra-updater [--kit DIR] rollback      back to kit-before-update, and the join replayed
//	dendra-updater [--kit DIR] selftest
//	dendra-updater [--kit DIR] stage-check   the staged release verified again, as key=value lines
//	dendra-updater plans <tree>              the plans a tree's binary applies, as key=value lines
//	dendra-updater service print [--user U] [--binary PATH]
//	dendra-updater statement <tag> <commit> <kit_version> <consensus_epoch> <normal|urgent>
//	dendra-updater cosign --key <private key file> <tag> <commit> <kit_version> <consensus_epoch> <normal|urgent>
//	dendra-updater revocation revoke-<n> tag:<release tag>|key:<fingerprint>...
//	dendra-updater cosign-revocation --key <private key file> revoke-<n> tag:<release tag>|key:<fingerprint>...
//	dendra-updater network payload <name>.conf      the text a network file's signer signs (network.go)
//	dendra-updater network verify (--signers FILE | --kit DIR) <name>.conf
//	                                         a network file's signature, as the miner verifies it (G102)
//	dendra-updater image-pin --tag <vX.Y.Z> --file <miner-image.txt|node-image.txt|cloud-image.txt>
//	    --min-epoch <N> [--kit <dir>] [--signers <file>] [--base <https URL>] [--json]
//	                                         the image a release pins, from its signed files (imagepin.go);
//	                                         its --kit is the kit's root, which holds docker/RELEASE_SIGNERS
//
// The kit is --kit, else DENDRA_MINER_KIT, else the directory two levels above the binary when it sits in
// <kit>/updater/bin. Exit codes, three answers and never two: 0 nothing to do, or done; 1 failed (rolled
// back); 2 refused, nothing moved; 3 not measured, nothing moved.
package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: dendra-updater [--kit DIR] plan|apply|run|status [--json]|on|off|rollback|selftest|stage-check; dendra-updater plans <tree>; dendra-updater service print; dendra-updater statement|cosign ...; dendra-updater network payload <name>.conf | network verify (--signers FILE | --kit DIR) <name>.conf; dendra-updater image-pin --tag <vX.Y.Z> --file <miner-image.txt|node-image.txt|cloud-image.txt> --min-epoch N [--kit DIR] [--signers FILE] [--base URL] [--json]")
}

func locateKit(flag string) (*kit, error) {
	dir := flag
	if dir == "" {
		dir = os.Getenv("DENDRA_MINER_KIT")
	}
	if dir == "" {
		exe, err := os.Executable()
		if err == nil {
			bin := filepath.Dir(exe)
			if filepath.Base(bin) == "bin" && filepath.Base(filepath.Dir(bin)) == "updater" {
				dir = filepath.Dir(filepath.Dir(bin))
			}
		}
	}
	if dir == "" {
		return nil, fmt.Errorf("no kit named: pass --kit <the installed kit directory>, or set DENDRA_MINER_KIT")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &kit{Dir: abs, Repo: filepath.Clean(filepath.Join(abs, "..", ".."))}, nil
}

// newRunner prepares a pass: the tool's own directory, its record and its seed.
func newRunner(k *kit, mode string, stdout io.Writer) (*runner, error) {
	if err := os.MkdirAll(k.own(), 0o755); err != nil {
		return nil, fmt.Errorf("%s cannot be made: %v", k.own(), err)
	}
	st, note, err := loadState(k.own())
	if err != nil {
		return nil, fmt.Errorf("the record of this tool cannot be read: %v", err)
	}
	seed, err := loadSeed(k.own())
	if err != nil {
		return nil, fmt.Errorf("the spread seed cannot be made: %v", err)
	}
	r := &runner{k: k, mode: mode, logPath: filepath.Join(k.own(), "updater.log"), now: time.Now, st: st, seed: seed,
		waitFn: time.Sleep, doc: &statusDoc{}}
	if stdout != nil {
		r.stdout = stdout
	}
	if note != "" {
		r.say("[updater] " + note)
	}
	return r, nil
}

// onePass runs a pass and keeps its record.
func onePass(k *kit, mode string, stdout io.Writer) (*runner, *outcome) {
	r, err := newRunner(k, mode, stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[updater] not measured: "+err.Error())
		return nil, &outcome{codeUnmeasured, "state", err.Error()}
	}
	o := r.pass()
	r.finish(o)
	if err := r.st.save(k.own()); err != nil {
		r.say("[updater] note: the record of this pass could not be written: " + err.Error())
	}
	return r, o
}

func main() {
	os.Exit(updaterCommand(os.Args[1:]))
}

func updaterCommand(args []string) int {
	kitFlag := ""
	if len(args) >= 2 && args[0] == "--kit" {
		kitFlag, args = args[1], args[2:]
	}
	if len(args) == 0 {
		usage()
		return codeRefused
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "image-plans":
		return imagePlansVerb(rest)
	case "mainnet-control", "mainnet-node-control":
		if len(rest) != 3 {
			fmt.Fprintln(os.Stderr, "The mainnet control needs the clone, installed chain directory and action.")
			return codeRefused
		}
		err := controlInstalled(rest[0], rest[1], rest[2], verb == "mainnet-node-control", func(repo, root, plan, tag string) (*imagePinResult, error) {
			return governedImage(repo, root, plan, tag, "", nil)
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return codeOK
	case "plans":
		return plansVerb(rest)
	case "service":
		return servicePrint(kitFlag, rest)
	case "statement":
		return statementVerb(rest, "")
	case "cosign":
		if len(rest) < 2 || rest[0] != "--key" {
			fmt.Fprintln(os.Stderr, "usage: dendra-updater cosign --key <private key file> <tag> <commit> <kit_version> <consensus_epoch> <normal|urgent>")
			return codeRefused
		}
		return statementVerb(rest[2:], rest[1])
	case "revocation":
		return revocationVerb(rest, "")
	case "cosign-revocation":
		if len(rest) < 4 || rest[0] != "--key" {
			fmt.Fprintln(os.Stderr, "usage: dendra-updater cosign-revocation --key <private key file> revoke-<n> tag:<release tag>|key:<fingerprint>...")
			return codeRefused
		}
		return revocationVerb(rest[2:], rest[1])
	case "network", "image-pin":
		// These commands take the signer root after the verb.
		if kitFlag != "" {
			where := "image-pin"
			if verb == "network" {
				where = "network verify"
			}
			fmt.Fprintf(os.Stderr, "[updater] %s refused: pass --kit after %s, as the root of the installed kit that holds docker/RELEASE_SIGNERS\n", verb, where)
			return codeRefused
		}
		if verb == "network" {
			return networkVerb(rest, os.Stdout, os.Stderr)
		}
		return imagePinVerb(rest, os.Stdout, os.Stderr, nil)
	}
	return kitCommand(kitFlag, verb, rest)
}

func imagePlansVerb(rest []string) int {
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "image-plans needs the upgrade handler source file")
		return codeRefused
	}
	b, err := os.ReadFile(rest[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeUnmeasured
	}
	plans := readPlans(string(b))
	if plans.State == "unreadable" {
		fmt.Fprintln(os.Stderr, plans.Why)
		return codeRefused
	}
	fmt.Println("plans=" + plans.Plans)
	return codeOK
}

func plansVerb(rest []string) int {
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "[updater] plans needs a tree: plans <dir>")
		return codeRefused
	}
	pr := plansOfTree(rest[0])
	fmt.Printf("plans_state=%s\nplans=%s\nplans_why=%s\n", pr.State, pr.Plans, pr.Why)
	switch pr.State {
	case "read":
		return codeOK
	case "none":
		return codeRefused
	}
	return codeUnmeasured
}

func kitCommand(kitFlag, verb string, rest []string) int {
	if verb == "selftest" && kitFlag == "" && os.Getenv("DENDRA_MINER_KIT") == "" {
		return selftest(os.Stdout, nil, checkVector)
	}
	k, err := locateKit(kitFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[updater] refused: "+err.Error())
		return codeRefused
	}
	switch verb {
	case "plan", "apply":
		_, o := onePass(k, verb, os.Stdout)
		return o.Code
	case "run":
		return serviceRun(k, os.Stdout)
	case "status":
		return showStatus(k, len(rest) == 1 && rest[0] == "--json")
	case "on", "off":
		return setSwitch(k, verb == "on")
	case "rollback":
		return manualRollback(k)
	case "selftest":
		return selftest(os.Stdout, k, checkVector)
	case "stage-check":
		st, _, _ := loadState(k.own())
		if st == nil {
			st = newState()
		}
		r := &runner{k: k, mode: "stage-check", stdout: os.Stdout, now: time.Now, st: st, doc: &statusDoc{}}
		return r.stageCheckMode()
	}
	usage()
	return codeRefused
}

func showStatus(k *kit, asJSON bool) int {
	st, _, err := loadState(k.own())
	if err != nil {
		fmt.Fprintln(os.Stderr, "[updater] not measured: "+err.Error())
		return codeUnmeasured
	}
	d := st.Status
	if d != nil {
		d.Switch = "on"
		if k.val("DENDRA_AUTO_UPDATE") == "0" {
			d.Switch = "off"
		}
	}
	if asJSON {
		if printStatusJSON(os.Stdout, d) != nil {
			return codeUnmeasured
		}
		return codeOK
	}
	printStatusLines(os.Stdout, d)
	return codeOK
}

// setSwitch writes DENDRA_AUTO_UPDATE under the kit's lock.
func setSwitch(k *kit, on bool) int {
	if _, err := os.Stat(k.env()); err != nil {
		fmt.Printf("[updater] refused: no kit here (%s).\n", k.env())
		return codeRefused
	}
	lk := &kitLock{Dir: k.lockDir(), Pid: os.Getpid()}
	if _, err := lk.acquire(60*time.Second, func(s string) { fmt.Println(s) }); err != nil {
		fmt.Printf("[updater] refused: %v\n", err)
		return codeRefused
	}
	defer lk.release()
	v := "0"
	if on {
		v = "1"
	}
	if err := k.set("DENDRA_AUTO_UPDATE", v, false); err != nil {
		fmt.Printf("[updater] FAILED: %s could not be written: %v\n", k.env(), err)
		return codeFailed
	}
	fmt.Printf("[updater] automatic update is %s (DENDRA_AUTO_UPDATE=%s in %s).\n", map[bool]string{true: "on", false: "off"}[on], v, k.env())
	return codeOK
}

// manualRollback brings the clone back to kit-before-update and replays the recorded join.
func manualRollback(k *kit) int {
	r, err := newRunner(k, "apply", os.Stdout)
	if err != nil {
		fmt.Println("[updater] not measured: " + err.Error())
		return codeUnmeasured
	}
	lk := &kitLock{Dir: k.lockDir(), Pid: os.Getpid()}
	if _, err := lk.acquire(envWait("DENDRA_KIT_UPDATE_LOCK_WAIT_S", 900, 86400), r.say); err != nil {
		r.refuse("lock", err.Error())
		return codeRefused
	}
	defer lk.release()
	if m, ok := readMarker(k.pending()); ok && m["upgrade_plan"] != "" {
		r.refuse("upgrade-in-progress", "a governed upgrade is in progress (the marker names plan "+m["upgrade_plan"]+"): nothing is rolled back past the halt.")
		return codeRefused
	}
	rr, ref := readRerun(k)
	if ref != nil {
		r.refuse(ref.Key, ref.Why)
		return codeRefused
	}
	if k.project() == "" {
		r.refuse("network", "the kit must record one DENDRA_NETWORK in its .env.")
		return codeRefused
	}
	r.rr = rr
	before := gitIn(k.Repo, "rev-parse", "-q", "--verify", "refs/heads/kit-before-update").text()
	if before == "" {
		r.refuse("rollback", "this clone has no branch kit-before-update: there is no previous tree to go back to.")
		return codeRefused
	}
	if o := r.readClone(); o != nil {
		return o.Code
	}
	r.cand = r.tagNow
	if r.cand == "" {
		r.cand = r.head
	}
	r.head, r.branch = before, ""
	o := r.rollback("rollback asked by hand")
	r.finish(o)
	r.st.save(k.own())
	return o.Code
}

func servicePrint(kitFlag string, rest []string) int {
	if len(rest) == 0 || rest[0] != "print" {
		fmt.Fprintln(os.Stderr, "usage: dendra-updater [--kit DIR] service print [--user U] [--binary PATH]")
		return codeRefused
	}
	k, err := locateKit(kitFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[updater] refused: "+err.Error())
		return codeRefused
	}
	u := ""
	if cu, err := user.Current(); err == nil {
		u = cu.Username
	}
	bin := filepath.Join(k.own(), "bin", "dendra-updater")
	for i := 1; i+1 < len(rest); i += 2 {
		switch rest[i] {
		case "--user":
			u = rest[i+1]
		case "--binary":
			bin = rest[i+1]
		}
	}
	if u == "" || u == "root" {
		fmt.Fprintln(os.Stderr, "[updater] refused: the service runs as the kit's own user, never root: pass --user <the account in the docker group that owns the clone>")
		return codeRefused
	}
	printUnit(os.Stdout, u, bin, k.Dir)
	return codeOK
}

// statementVerb prints the release statement, or with a key file the cosign line of a signer
// (ssh-keygen -Y sign under dendra-release-statement: the key never enters this process).
func statementVerb(a []string, keyFile string) int {
	if len(a) != 5 {
		fmt.Fprintln(os.Stderr, "usage: <tag> <commit> <kit_version> <consensus_epoch> <normal|urgent>")
		return codeRefused
	}
	kit, e1 := strconv.ParseInt(a[2], 10, 64)
	ep, e2 := strconv.ParseInt(a[3], 10, 64)
	if !releaseTagRE.MatchString(a[0]) || !hex40RE.MatchString(a[1]) || e1 != nil || e2 != nil || (a[4] != "normal" && a[4] != "urgent") {
		fmt.Fprintln(os.Stderr, "[updater] refused: a release tag, a commit of 40 hexadecimal digits, two decimal gates, normal or urgent")
		return codeRefused
	}
	return signedText(formatStatement(a[0], a[1], kit, ep, a[4] == "urgent"), keyFile, nsStatement)
}

// revocationVerb prints the revocation statement of a tag revoke-<n> from items tag:<release tag> or
// key:<fingerprint>, or with a key file the cosign line of a signer (namespace dendra-revocation).
func revocationVerb(a []string, keyFile string) int {
	if len(a) < 2 {
		fmt.Fprintln(os.Stderr, "usage: revoke-<n> tag:<release tag>|key:<fingerprint>...")
		return codeRefused
	}
	st, err := formatRevocation(a[0], a[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "[updater] refused: "+err.Error())
		return codeRefused
	}
	return signedText(st, keyFile, nsRevocation)
}

// signedText prints st, or the cosign line of st signed under ns with the key file.
func signedText(st []byte, keyFile, ns string) int {
	if keyFile == "" {
		os.Stdout.Write(st)
		return codeOK
	}
	d, err := os.MkdirTemp("", "dendra-cosign-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeUnmeasured
	}
	defer os.RemoveAll(d)
	f := filepath.Join(d, "statement")
	if err := os.WriteFile(f, st, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeUnmeasured
	}
	res := runCmd("", nil, 10*time.Minute, "ssh-keygen", "-q", "-Y", "sign", "-f", keyFile, "-n", ns, f)
	if !res.ok() {
		fmt.Fprintln(os.Stderr, "[updater] FAILED: ssh-keygen -Y sign: "+strings.TrimSpace(res.both()))
		return codeFailed
	}
	armored, err := os.ReadFile(f + ".sig")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeFailed
	}
	blob, err := dearmorSSHSig(armored)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeFailed
	}
	if _, err := parseSSHSig(blob); err != nil {
		fmt.Fprintln(os.Stderr, "[updater] refused: "+err.Error())
		return codeRefused
	}
	fmt.Println(cosignPrefix + base64.StdEncoding.EncodeToString(blob))
	return codeOK
}
