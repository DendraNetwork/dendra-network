package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() { verbs["exit"] = exitCLI }

// The run lock follows the key volume, including when exit runs in a separate container.
func lockMinerRun(dir string) (func(), error) {
	return lockMinerFile(dir, ".miner-run.lock")
}

type minerRun struct {
	dir          string
	drainAtStart []byte
	release      func()
}

// beginMinerRun is shared by both daemon entry points and holds the key volume through shutdown.
func beginMinerRun(dir string) (*minerRun, error) {
	release, err := lockMinerRun(dir)
	if err != nil {
		return nil, err
	}
	record, err := readExitRecord(dir)
	if err == nil && record != nil {
		err = errors.New("the identity has left or has an exit in progress; read " + hostcmd.Stopped("exit --help"))
	}
	if err == nil {
		err = removeIfPresent(filepath.Join(dir, ".miner-stop-ack"))
	}
	if err != nil {
		release()
		return nil, err
	}
	drain, err := os.ReadFile(filepath.Join(dir, "drain"))
	if err != nil && !os.IsNotExist(err) {
		release()
		return nil, err
	}
	return &minerRun{dir: dir, drainAtStart: drain, release: release}, nil
}

// Only a daemon already started when the drain was requested can acknowledge its stop.
func (r *minerRun) acknowledgeStop() {
	request, err := os.ReadFile(filepath.Join(r.dir, "drain"))
	if err == nil && wire.HashPattern.Match(request) && !bytes.Equal(request, r.drainAtStart) {
		if err := wire.PrivateWrite(filepath.Join(r.dir, ".miner-stop-ack"), request); err != nil {
			fmt.Fprintln(os.Stderr, "could not save the stop acknowledgement:", err)
		}
	}
}

func minerStopAcknowledged(dir string) bool {
	request, err := os.ReadFile(filepath.Join(dir, "drain"))
	if err != nil || !wire.HashPattern.Match(request) {
		return false
	}
	stopped, err := os.ReadFile(filepath.Join(dir, ".miner-stop-ack"))
	return err == nil && bytes.Equal(request, stopped)
}

func lockMinerFile(dir, name string) (func(), error) {
	lock, release := selftest.OneAtATime(selftest.Env{"DENDRA_SELFTEST_LOCK": filepath.Join(dir, name)}, dir)
	switch lock {
	case selftest.Held:
		return release, nil
	case selftest.Busy:
		return nil, fmt.Errorf("%s is in use", name)
	default:
		return nil, fmt.Errorf("%s could not be locked", name)
	}
}

type exitRecord struct {
	Miner, Chain, TxHash string
	Signed               string `json:",omitempty"`
	Confirmed            bool
}

func exitRecordPath(dir string) string { return filepath.Join(dir, "exit-state.json") }

func readExitRecord(dir string) (*exitRecord, error) {
	raw, err := os.ReadFile(exitRecordPath(dir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record exitRecord
	if err := json.Unmarshal(raw, &record); err != nil || record.Miner == "" || record.Chain == "" ||
		(record.TxHash != "" && !wire.HashPattern.MatchString(record.TxHash)) {
		return nil, errors.New("the exit record is unreadable")
	}
	return &record, nil
}

func saveExitRecord(dir string, r *exitRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(exitRecordPath(dir), b)
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func exitCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner exit", flag.ContinueOnError)
	dir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of signed network files")
	drain := flags.Bool("drain", false, "stop taking new work while the miner finishes existing work")
	undrain := flags.Bool("undrain", false, "allow the miner to work or join again")
	yes := flags.Bool("yes", false, "leave the network once the miner service is stopped")
	signed := flags.String("signed", "", "the owner's signed delete-miner JSON file, or - for stdin (with --yes)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitStopped
		}
		return exitRefused
	}
	if flags.NArg() != 0 || selected(*drain, *undrain, *yes) != 1 || *signed != "" && !*yes {
		return exitRefusal(errors.New("choose --drain, --undrain, or --yes after stopping the miner service"))
	}
	release, err := lockMinerFile(*dir, ".miner-exit.lock")
	if err != nil {
		return exitRefusal(err)
	}
	defer release()
	record, err := readExitRecord(*dir)
	if err != nil {
		return exitRefusal(err)
	}

	if *drain || *undrain {
		return changeDrain(*dir, record, *drain)
	}
	stopRelease, err := lockMinerRun(*dir)
	if err != nil {
		return exitRefusal(fmt.Errorf("the miner is still running (%w): %s", err, leave()))
	}
	defer stopRelease()
	acknowledged := minerStopAcknowledged(*dir)
	if !acknowledged && record == nil {
		return exitRefusal(errors.New("no stop acknowledgement for this drain; start the miner, run " +
			hostcmd.Miner("exit --drain") + ", wait for its work to finish, then " + leave()))
	}
	settings, err := config.Load(*conf)
	if err != nil {
		return exitRefusal(err)
	}
	network, err := config.LoadNetwork(*networks, settings.Network)
	if err != nil {
		return exitRefusal(err)
	}
	mid, _ := identity.Resume(identity.MigrateResolvedIdentity(*dir), "")
	if !safeKey.MatchString(mid) || !strings.HasPrefix(mid, "dm1") {
		return exitRefusal(errors.New("the key directory has no resolved miner identity"))
	}
	if record != nil && (record.Miner != mid || record.Chain != network.ChainID) {
		return exitRefusal(errors.New("the exit record belongs to a different miner or chain"))
	}
	node, local := settings.Nodes(network)
	chaincli.Choose(minerNodes(node, local, network.ChainID, nil))
	defer chaincli.Choose(nil)
	chainID, err := pinnedChain(network.ChainID, node)
	if err != nil {
		return exitRefusal(err)
	}
	c := &chaincli.Chain{ID: mid, Node: node, ChainID: chainID}
	return leaveChain(*dir, *signed, network.MinGasPrice, c, record, acknowledged)
}

func selected(options ...bool) int {
	n := 0
	for _, on := range options {
		if on {
			n++
		}
	}
	return n
}

func exitRefusal(err error) int {
	fmt.Fprintln(os.Stderr, "exit refused:", err)
	return exitRefused
}

func changeDrain(dir string, record *exitRecord, drain bool) int {
	d := filepath.Join(dir, "drain")
	if drain {
		if record != nil {
			return exitRefusal(errors.New("an exit is already recorded; read it with " + hostcmd.Stopped("exit --yes") +
				" while the miner is stopped"))
		}
		var nonce [32]byte
		rand.Read(nonce[:])
		if err := wire.PrivateWrite(d, []byte(fmt.Sprintf("%x", nonce))); err != nil {
			return exitRefusal(err)
		}
		fmt.Println("Drain requested. Keep the miner running while existing work finishes.")
		fmt.Println("When that work is finished, " + leave() + ".")
		return exitStopped
	}

	if record != nil && !record.Confirmed {
		return exitRefusal(errors.New("an exit transaction may still land; run " + hostcmd.Stopped("exit --yes") +
			" to check it"))
	}
	// Remove the completed exit record last. A restart during this command still sees the block.
	if err := removeIfPresent(d); err != nil {
		return exitRefusal(err)
	}
	if err := removeIfPresent(exitRecordPath(dir)); err != nil {
		return exitRefusal(err)
	}
	fmt.Println("Drain cleared. The miner may work or join again.")
	return exitStopped
}

func leaveChain(dir, signed, gasPrice string, c *chaincli.Chain, record *exitRecord, acknowledged bool) int {
	reg := identity.Registry(c, c.ID)
	if reg.State == identity.RegistryUnread {
		fmt.Fprintln(os.Stderr, "exit could not read the miner registration:", reg.Why)
		return exitUnproven
	}
	if record != nil && record.TxHash != "" {
		// The receipt survives an RPC switch, including a node that predates the registration.
		tx, err := c.Read("query", "tx", record.TxHash, "--output", "json")
		if err == nil {
			h, hok := wire.UintValue(tx["height"])
			code, cok := wire.ZeroUint(tx, "code")
			if hok && h > 0 && cok && strings.EqualFold(wire.Text(tx["txhash"]), record.TxHash) {
				if code != 0 {
					return exitRejected(dir, "delete-miner was included and failed: "+wire.Text(tx["raw_log"]))
				}
				return confirmExit(dir, c, record, h)
			}
		}
	}
	if reg.State == identity.RegistryAbsent {
		fmt.Fprintln(os.Stderr, "exit unverified: the registration is absent, but no successful delete-miner "+
			"inclusion was read")
		return exitUnproven
	}
	if record != nil {
		if record.Confirmed {
			return exitRefusal(errors.New("the chain lists this miner again; clear the previous exit with --undrain first"))
		}
		if !acknowledged {
			return exitRefusal(errors.New("the pending exit has no miner stop acknowledgement; rebroadcast refused"))
		}
		return broadcastExit(dir, c, record, reg.Creator, false)
	}
	return submitExit(dir, signed, gasPrice, c, reg)
}

func leave() string {
	return "stop the miner with " + hostcmd.Service("stop", "miner", "") + " and leave the network with " + hostcmd.Stopped("exit --yes")
}

const deleteMiner = "delete-miner"

func submitExit(dir, signed, gasPrice string, c *chaincli.Chain, reg identity.Registration) int {
	refuse := func(why string) int {
		fmt.Fprintln(os.Stderr, "exit refused:", why)
		return exitRefused
	}
	if reg.Creator == "" {
		return refuse("the registry did not name the miner's creator")
	}
	var raw string
	var err error
	if signed != "" {
		raw, err = signedExit(signed)
	} else {
		price, err := chaincli.GasPrice(c.ChainID, gasPrice)
		if err != nil {
			return refuse(err.Error())
		}
		fee := []string{"--gas-prices", price}
		prepared := identity.PrepareOwnerTx(deleteMiner, []string{c.ID}, reg.Creator, c.ChainID, c.NodeFlags(), fee, c.ID)
		if !prepared.OK {
			return refuse(strings.TrimSpace(prepared.Why + " " + prepared.ChainSaid))
		}
		k, keyErr := identity.OpenKeyring(identity.KeyringDirFor(dir))
		if keyErr == nil {
			if state, addr := k.ReadKey(c.ID); state != identity.KeyPresent || addr != reg.Creator {
				k = nil
			}
		}
		if k == nil || keyErr != nil {
			fmt.Println(prepared.Unsigned)
			fmt.Fprintln(os.Stderr, "Save the JSON as delete-miner.json and sign it on the machine that holds the creator key.")
			fmt.Fprintln(os.Stderr, identity.Shell(identity.OwnerSignArgv("delete-miner.json", reg.Creator, c.ChainID, prepared.AccountNumber, prepared.Sequence, "delete-miner.signed.json")))
			fmt.Fprintln(os.Stderr, "Keep the miner stopped. In the folder of the signed JSON, run "+hostcmd.Signed("delete-miner.signed.json")+".")
			return exitUnproven
		}
		raw, err = signExit(dir, c, k, prepared)
		if err != nil {
			return refuse(err.Error())
		}
	}
	if err != nil {
		return refuse(err.Error())
	}
	if why := identity.CheckOwnerTx(raw, deleteMiner, reg.Creator, c.ID, true); why != "" {
		return refuse(why)
	}
	encoded, stderr, err := chaincli.Command(raw, "tx", "encode", "-")
	if err != nil {
		return refuse("the signed transaction could not be encoded: " + identity.FirstLine(stderr, err.Error()))
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(data) == 0 {
		return refuse("the encoded transaction is unreadable")
	}
	// The same signed transaction can be submitted again after an interrupted RPC call.
	hash := fmt.Sprintf("%X", sha256.Sum256(data))
	record := &exitRecord{Miner: c.ID, Chain: c.ChainID, Signed: raw, TxHash: hash}
	if err := saveExitRecord(dir, record); err != nil {
		return refuse(err.Error())
	}
	return broadcastExit(dir, c, record, reg.Creator, true)
}

func signExit(dir string, c *chaincli.Chain, k *identity.Keyring, prepared identity.OwnerPrepared) (string, error) {
	file, err := os.CreateTemp(dir, ".delete-miner-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(prepared.Unsigned)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", err
	}
	args := identity.OwnerSignArgv(file.Name(), c.ID, c.ChainID, prepared.AccountNumber, prepared.Sequence, "")
	args = append(args[1:len(args)-2], k.Flags()...)
	out, stderr, err := chaincli.Command(k.Input(), args...)
	if err != nil {
		return "", fmt.Errorf("delete-miner could not be signed: %s", identity.FirstLine(stderr, err.Error()))
	}
	return out, nil
}

func broadcastExit(dir string, c *chaincli.Chain, record *exitRecord, creator string, first bool) int {
	if why := identity.CheckOwnerTx(record.Signed, deleteMiner, creator, c.ID, true); why != "" {
		fmt.Fprintln(os.Stderr, "prepared exit is unreadable:", why)
		return exitUnproven
	}
	args := append(identity.OwnerBroadcastArgv(c.NodeFlags())[1:], "--output", "json")
	out, stderr, err := chaincli.Command(record.Signed, args...)
	doc, code, ok := chaincli.Transaction(out)
	if ok && code != 0 && !chaincli.InMempoolCache(doc, code) && strings.EqualFold(wire.Text(doc["txhash"]), record.TxHash) {
		return exitRejected(dir, "the node rejected delete-miner: "+wire.Text(doc["raw_log"]))
	}
	if first && (!ok || !strings.EqualFold(wire.Text(doc["txhash"]), record.TxHash)) {
		fmt.Fprintln(os.Stderr, "the broadcast outcome is unreadable; keep the miner stopped and run "+hostcmd.Stopped("exit --yes")+" again:", record.TxHash, identity.FirstLine(stderr, fmt.Sprint(err)))
		return exitUnproven
	}
	response, _ := json.Marshal(map[string]string{"txhash": record.TxHash})
	return verifyExit(dir, c, record, string(response))
}

func signedExit(path string) (string, error) {
	f := os.Stdin
	if path != "-" {
		var err error
		f, err = os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
	}
	b, err := io.ReadAll(io.LimitReader(f, config.MaxFileBytes+1))
	if len(b) > config.MaxFileBytes {
		return "", errors.New("the signed transaction exceeds the input limit")
	}
	return string(b), err
}

func verifyExit(dir string, c *chaincli.Chain, r *exitRecord, response string) int {
	height, accepted := c.Fate(response)
	if height > 0 && !accepted {
		d, err := c.Read("query", "tx", r.TxHash, "--output", "json")
		code, ok := wire.ZeroUint(d, "code")
		if err == nil && ok && code != 0 && strings.EqualFold(wire.Text(d["txhash"]), r.TxHash) {
			return exitRejected(dir, "delete-miner was included and failed: "+wire.Text(d["raw_log"]))
		}
	}
	if !accepted {
		fmt.Fprintln(os.Stderr, "exit inclusion is unverified; keep the miner stopped and run "+hostcmd.Stopped("exit --yes")+" again:", r.TxHash)
		return exitUnproven
	}
	return confirmExit(dir, c, r, height)
}

func confirmExit(dir string, c *chaincli.Chain, r *exitRecord, included uint64) int {
	st, err := c.Read("status")
	syncInfo := wire.Obj(st["sync_info"])
	if syncInfo == nil {
		syncInfo = wire.Obj(st["SyncInfo"])
	}
	height, ok := wire.UintValue(syncInfo["latest_block_height"])
	if err != nil || !ok || height < included || identity.RegistryAt(c, c.ID, height).State != identity.RegistryAbsent {
		fmt.Fprintln(os.Stderr, "exit removal is unverified; keep the miner stopped and run "+hostcmd.Stopped("exit --yes")+" again:", r.TxHash)
		return exitUnproven
	}
	r.Confirmed, r.Signed = true, ""
	if err := saveExitRecord(dir, r); err != nil {
		fmt.Fprintln(os.Stderr, "exit confirmed on chain, but the local record could not be saved:", err)
		return exitFailed
	}
	return announceExit(c.ID)
}

func exitRejected(dir, why string) int {
	fmt.Fprintln(os.Stderr, why)
	if err := removeIfPresent(exitRecordPath(dir)); err != nil {
		fmt.Fprintln(os.Stderr, "the local exit record could not be cleared:", err)
	} else {
		fmt.Fprintln(os.Stderr, "Start the miner again with "+hostcmd.Service("start", "miner", "")+" to finish any outstanding work. Use "+hostcmd.Miner("exit --undrain")+" to take new work.")
	}
	return exitFailed
}

func announceExit(mid string) int {
	fmt.Printf("%s is no longer registered. The miner stays stopped. To join again, run "+hostcmd.Stopped("exit --undrain")+" first.\n", mid)
	return exitStopped
}
