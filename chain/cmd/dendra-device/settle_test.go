package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

func TestOpeningSequenceEvidence(t *testing.T) {
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"stable", "another key owns the job", "empty", "unavailable", "ambiguous", "index changed", "foreign signature", "sequence went back", "job appeared", "wrong receipt hash", "foreign journal", "failed receipt with job", "wrong job id", "two openings at the same sequence", "journaled occupant", "journaled occupant without index",
		// The pending job must survive a contradictory receipt or a failed second job read.
		"wrong signer by hash", "two receipt signers", "invalid owner on second read", "second job read unavailable", "hash and second job read unavailable",
	} {
		t.Run(tc, func(t *testing.T) {
			fixture := newOpeningIndex(t, tc, key)
			f, j := fixture.net, fixture.journal
			hc := &http.Client{Transport: memoryTransport(fixture.serve)}
			d := device{key: key, addr: pinned12Addr, journal: j, net: &network{ChainID: f.nodeChain}, node: &node{"http://127.0.0.1", hc}}
			pin, resolveErr := d.resolveEarlier(t.Context())
			indexReads, firstRaw, hash := fixture.indexReads, fixture.firstRaw, fixture.hash
			switch tc {
			case "invalid owner on second read", "second job read unavailable", "hash and second job read unavailable":
				lines, err := j.lines()
				if err != nil || strings.Contains(strings.Join(lines, "\n"), " open-abandoned ") || indexReads != 2 {
					t.Fatalf("expected two index reads and no abandonment: %d reads, journal %v, error %v", indexReads, lines, err)
				}
			}
			pending, _, err := j.pendingOpens()
			if err != nil {
				t.Fatal(err)
			}
			if tc == "stable" || tc == "another key owns the job" {
				lines, err := j.lines()
				if err != nil || len(pending) != 0 || pin != nil || resolveErr != nil || !strings.Contains(lines[len(lines)-1], "open-abandoned sequence taken by tx="+hash) {
					t.Fatalf("missing journal proof: %v, %v, %v", lines, resolveErr, err)
				}
			} else if resolveErr == nil || pin != nil || len(pending) != 1 || pending[0].step != "open-signed" || firstRaw != nil && pending[0].jid != "other" {
				t.Fatalf("expected a pending opening, got %v, pin %v, error %v", pending, pin, resolveErr)
			}
		})
	}
}

type openingIndexFixture struct {
	t                     *testing.T
	tc, jid, hash, target string
	net                   *fakeNet
	journal               *journal
	key                   *secp256k1.PrivKey
	raw, firstRaw         []byte
	indexReads, code      int
}

func newOpeningIndex(t *testing.T, tc string, key *secp256k1.PrivKey) *openingIndexFixture {
	t.Helper()
	var err error
	f := &fakeNet{nodeChain: "dendra-local", accts: map[string]*fakeAcct{pinned12Addr: {num: 2, seq: 4}}, jobs: map[string]*fakeJob{}}
	j := &journal{path: filepath.Join(t.TempDir(), "journal.log"), now: time.Now}
	const jid = "dev0123456789abcdef0123"
	target := strings.Repeat("A", 64)
	signer := key
	if tc == "foreign signature" {
		signer = secp256k1.GenPrivKey()
	}
	raw := occupantBytes(t, signer, bech32Of(signer.PubKey().(*secp256k1.PubKey)), "")
	hash := fmt.Sprintf("%X", sha256.Sum256(raw))
	if tc == "failed receipt with job" {
		target = hash
	}
	owner := pinned12Addr
	if tc == "foreign journal" {
		owner = bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey))
	}
	if err := j.note(jid, "opening", "chain=dendra-local model=text escrow_udndr=1 max_udndr=200 client="+owner); err != nil {
		t.Fatal(err)
	}
	var firstRaw []byte
	if tc == "two openings at the same sequence" || strings.HasPrefix(tc, "journaled occupant") {
		pub := key.PubKey().(*secp256k1.PubKey)
		firstRaw, err = buildTx([]sdk.Msg{openJobMsg(pinned12Addr, jid, 1, "text")}, 100, nil, pub, key, f.nodeChain, account{Number: 2}, 0)
		if err != nil {
			t.Fatal(err)
		}
		target = fmt.Sprintf("%X", sha256.Sum256(firstRaw))
	}
	if err := j.note(jid, "open-signed", "tx="+target+" seq=0 fee_udndr=1"); err != nil {
		t.Fatal(err)
	}
	if firstRaw != nil {
		if err := j.note("other", "opening", "chain=dendra-local client="+owner); err != nil {
			t.Fatal(err)
		}
		otherHash := hash
		if tc == "journaled occupant without index" {
			otherHash = strings.Repeat("C", 64)
		}
		if err := j.note("other", "open-signed", "tx="+otherHash+" seq=0 fee_udndr=1"); err != nil {
			t.Fatal(err)
		}
	}
	if tc == "another key owns the job" {
		f.jobs[jid] = &fakeJob{id: jid, creator: bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey)), state: "open", model: "text", fee: 1}
	}
	code := 0
	if tc == "failed receipt with job" {
		code = 5
	}
	indexReads := 0
	if strings.HasPrefix(tc, "journaled occupant") {
		if err := j.note(jid, "open-abandoned", "sequence taken by tx="+hash); err != nil {
			t.Fatal(err)
		}
		indexReads = 2
	}

	return &openingIndexFixture{t: t, tc: tc, jid: jid, hash: hash, target: target, net: f, journal: j, key: key, raw: raw, firstRaw: firstRaw, indexReads: indexReads, code: code}
}

func (i *openingIndexFixture) serve(w http.ResponseWriter, r *http.Request) {
	t, tc, f := i.t, i.tc, i.net
	jid, hash, target := i.jid, i.hash, i.target
	key, code, raw, firstRaw := i.key, i.code, i.raw, i.firstRaw
	switch p := r.URL.Path; {
	case p == txRoute+"/"+target && tc == "wrong signer by hash":
		signer := map[string]any{"sequence": "0", "public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": secp256k1.GenPrivKey().PubKey().Bytes()}}
		jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": target, "code": 8}, "tx": map[string]any{"auth_info": map[string]any{"signer_infos": []any{signer}}}})
	case p == txRoute+"/"+target && tc == "hash and second job read unavailable":
		http.Error(w, "upstream timed out", http.StatusGatewayTimeout)
	case strings.Contains(p, "/job/") && tc == "invalid owner on second read":
		if i.indexReads == 0 {
			http.Error(w, "job store unavailable", http.StatusServiceUnavailable)
			return
		}
		jsonOut(w, 200, map[string]any{"job": map[string]any{"job_id": jid, "client": "unknown"}})
	case strings.Contains(p, "/job/") && i.indexReads > 0 && (tc == "second job read unavailable" || tc == "hash and second job read unavailable"):
		http.Error(w, "job store unavailable", http.StatusServiceUnavailable)
	case strings.HasSuffix(p, "/txs"):
		if r.Method != "GET" || r.URL.Query().Get("query") != fmt.Sprintf("tx.acc_seq='%s/0'", pinned12Addr) {
			t.Fatalf("unexpected sequence lookup %s %s", r.Method, r.URL)
		}
		i.indexReads++
		total, indexed := 1, hash
		switch tc {
		case "empty":
			jsonOut(w, 200, map[string]any{"total": "0", "tx_responses": []any{}})
			return
		case "unavailable", "journaled occupant without index":
			http.Error(w, "index offline", http.StatusServiceUnavailable)
			return
		case "ambiguous":
			total = 2
		case "two openings at the same sequence", "journaled occupant":
			if i.indexReads > 2 {
				indexed = target
			}
		case "index changed":
			if i.indexReads > 1 {
				indexed = target
			}
		case "sequence went back":
			f.accts[pinned12Addr].seq = 0
		case "job appeared", "failed receipt with job":
			f.jobs[jid] = &fakeJob{id: jid, creator: pinned12Addr, model: "text", fee: 1, state: "open"}
		}
		jsonOut(w, 200, map[string]any{"total": total, "tx_responses": []any{map[string]any{"txhash": indexed, "code": code, "height": "30"}}})
	case strings.HasSuffix(p, "/"+hash) && i.indexReads > 0 && tc != "journaled occupant", firstRaw != nil && strings.HasSuffix(p, "/"+target) && i.indexReads > 2:
		info := map[string]any{"sequence": "0", "public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": key.PubKey().Bytes()}}
		signers := []any{info}
		if tc == "two receipt signers" {
			signers = append(signers, info)
		}
		jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": filepath.Base(p), "code": code, "height": "30"}, "tx": map[string]any{"auth_info": map[string]any{"signer_infos": signers}}})
	case strings.HasSuffix(p, "/blocks/30"):
		blockTx := raw
		if firstRaw != nil && i.indexReads > 2 {
			blockTx = firstRaw
		}
		jsonOut(w, 200, map[string]any{"block": map[string]any{"header": map[string]string{"height": "30"}, "data": map[string]any{"txs": [][]byte{blockTx}}}})
	case strings.HasSuffix(p, "/"+target) && tc == "wrong receipt hash":
		jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 0}})
	case strings.Contains(p, "/job/") && tc == "wrong job id":
		jsonOut(w, 200, map[string]any{"job": map[string]string{"job_id": "another"}})
	default:
		f.serveREST(w, r, p, nil)
	}
}

func TestSettleChecksTheJournalLockBeforeDiscovery(t *testing.T) {
	c := newCLI(t)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeKeyFile(filepath.Join(c.home, "key.json"), key, goodPass); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockJournal(filepath.Join(c.home, "journal.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	e := &env{configDir: c.configDir, now: time.Now, stderr: &c.err, stdout: &c.out, httpClient: &http.Client{Transport: memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		t.Error("settle reached discovery while another process held the journal lock")
		http.Error(w, "offline", http.StatusServiceUnavailable)
	})}}
	args := append([]string{"settle"}, c.common()...)
	args = append(args, "--info-url", "http://127.0.0.1/network-info.txt", "dev0123456789abcdef0123")
	if code := run(args, e); code == 0 || !strings.Contains(c.err.String(), "in use") {
		t.Fatalf("expected a busy journal, got %d: %s", code, &c.err)
	}
}
