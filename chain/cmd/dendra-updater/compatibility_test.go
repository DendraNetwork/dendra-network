package main

import (
	"bufio"
	"bytes"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/recorded"
)

func TestLegacyRefusalCache(t *testing.T) {
	const old = `{
 "schema":1,
 "seen":{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":{"tag":"v1.0.0","first_seen":"2026-10-24T05:59:55Z","first_height":41}},
 "refused":{"object aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":{"object":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tag":"v9.0.0","key":"header","depends_on":"object","why":"wrong name","when":"2026-10-24T05:59:55Z"}},
 "rev_refused":{"object bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":{"object":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","tag":"revoke-1","key":"header","depends_on":"object","why":"wrong name","when":"2026-10-24T05:59:55Z"}},
 "revoked":[{"from":"revoke-2","object":"cccccccccccccccccccccccccccccccccccccccc","tags":["v0.9.9"]}],
 "current":{"tag":"v0.9.8","object":"dddddddddddddddddddddddddddddddddddddddd","commit":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
 "history":null
}`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		st, note, err := loadState(dir)
		if err != nil || note != "" {
			t.Fatal(note, err)
		}
		r := &runner{st: st}
		const release = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		const revoke = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		if st.Current == nil || st.Current.Tag != "v0.9.8" ||
			st.Seen[release] == nil || st.Seen[release].FirstHeight != 41 ||
			len(st.Revoked) != 1 || !st.revocations().Tags["v0.9.9"] {
			t.Fatalf("pass %d lost state: %+v", pass, st)
		}
		for _, tc := range []struct {
			cache     map[string]cachedRefusal
			name, obj string
			want      bool
		}{
			{st.Refused, "v9.0.0", release, true},
			{st.Refused, "v1.0.0", release, false},
			{st.RevRefused, "revoke-1", revoke, true},
			{st.RevRefused, "revoke-3", revoke, false},
		} {
			c, ok := r.keptRefusal(tc.cache, remoteTag{Name: tc.name, Obj: tc.obj}, st.revocations())
			if ok != tc.want || ok && c.Key != "header" {
				t.Errorf("pass %d, %s: %+v, %t", pass, tc.name, c, ok)
			}
		}
		st.prune(map[string]bool{release: true, revoke: true}, r.stillHolds)
		if err := st.save(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyKitGates(t *testing.T) {
	kit, epoch := gate(" \t7 \r\n# kit version\n"), gate("17\t\r\n")
	if kit != "7" || epoch != "17" {
		t.Errorf("gate values %q and %q", kit, epoch)
	}
	const version = "kit_version= 7 \r\nconsensus_epoch=17\t\r\nsource_commit=0123456789abcdef0123456789abcdef01234567\r\n"
	if src, ref := releaseSource("v1.0.0", version, "7", "17"); ref != nil || src != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("version: %q, %v", src, ref)
	}
	f := newReleaseFixture(t)
	f.sigSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const record = "tag=v1.0.0\r\ncommit=0123456789abcdef0123456789abcdef01234567\r\nkit_version= 7 \r\nconsensus_epoch=17\t\r\nsigners_base=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\r\n"
	if err := os.MkdirAll(f.k.stageDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.stageRec(), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	if why := f.readStageRecord(); why != "" || f.stg.Kit != "7" || f.stg.Epoch != "17" || f.stg.MinerKind != "none" || f.stg.Disk != "" {
		t.Errorf("stage: %+v, %s", f.stg, why)
	}
}

func TestGitTagReplies(t *testing.T) {
	const refs = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\trefs/tags/v1.2.3\n" +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\trefs/tags/v1.2.3^{}\n" +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\trefs/tags/v1.10.0\n" +
		"cccccccccccccccccccccccccccccccccccccccc\trefs/tags/revoke-2\n"
	releases, revocations := parseRemoteTags(refs)
	if len(releases) != 2 || releases[0].Name != "v1.10.0" || releases[1].Name != "v1.2.3" ||
		releases[1].Obj != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ||
		len(revocations) != 1 || revocations[0].Name != "revoke-2" {
		t.Fatalf("refs: %v, %v", releases, revocations)
	}
	const raw = `object bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
type commit
tag v1.2.3
tagger Release <release@example.org> 1792818000 +0000

Release v1.2.3
`
	obj, err := parseTagObject([]byte(raw))
	if err != nil || !obj.namesItself("v1.2.3") || obj.namesItself("v1.10.0") || obj.SigKind != "none" {
		t.Fatalf("unsigned annotation: %+v, %v", obj, err)
	}
}

func TestGitHubReleaseRedirect(t *testing.T) {
	const asset = "https://release-assets.githubusercontent.com/github-production-release-asset/123/456?sp=r&sv=2018-11-09"
	runPinCase(t, pinCase{args: pinArgs("--file", "miner-image.txt"),
		out: "ghcr.io/dendranetwork/dendra-miner@sha256:a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1\n",
		prep: func(r *pinRelease) {
			r.files["miner-image.txt"] = `# built-for: kit_version=7 consensus_epoch=16 release=v1.2.3
DENDRA_MINER_IMAGE=ghcr.io/dendranetwork/dendra-miner@sha256:a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1
`
			path := r.url("miner-image.txt")
			r.routes[path] = func(req *http.Request) (*http.Response, error) {
				resp := pinResponse(req, http.StatusFound, nil, 0)
				resp.Header.Set("Location", asset)
				return resp, nil
			}
			r.post = func(m map[string][]byte) { m[asset] = m[path] }
		}})
}

func TestCometUpgradeReplies(t *testing.T) {
	const base = "http://rpc.invalid"
	old := rpcClient
	t.Cleanup(func() { rpcClient = old })
	z := recorded.Read(t, "testdata/dendrad.txt")
	name := "starting"
	rpcClient = &http.Client{Transport: pinTransport(func(req *http.Request) (*http.Response, error) {
		path, err := fs.ReadFile(z, name+".request")
		if err != nil || string(path) != req.URL.RequestURI()+"\n" {
			t.Fatalf("request for %s: %v, %v", name, req.URL, err)
		}
		data, err := fs.ReadFile(z, name+".http")
		if err != nil {
			t.Fatal(err)
		}
		return http.ReadResponse(bufio.NewReader(bytes.NewReader(data)), req)
	})}
	if h := chainHeight(base, "testnet"); h != 0 {
		t.Errorf("restart: %d", h)
	}
	name = "ready"
	if h := chainHeight(base, "testnet"); h != 2 || chainHeight(base, "mainnet") != -1 {
		t.Errorf("ready: %d", h)
	}
	name = "applied"
	if h := appliedHeight(base, "v17"); h != "0" {
		t.Errorf("no applied plan: %q", h)
	}

	for _, tc := range []struct{ reply, want string }{
		{`{"jsonrpc":"2.0","id":-1,"result":{"response":{"code":0,"height":"42","value":"CCo="}}}`, "42"},
		{`{"jsonrpc":"2.0","id":-1,"result":{"response":{"height":"42"}}}`, "0"},
		{`{"jsonrpc":"2.0","id":-1,"result":{"response":{"code":18,"height":"0","value":null}}}`, "?"},
	} {
		rpcClient = &http.Client{Transport: pinTransport(func(req *http.Request) (*http.Response, error) {
			return pinResponse(req, 200, []byte(tc.reply), int64(len(tc.reply))), nil
		})}
		if h := appliedHeight(base, "v17"); h != tc.want {
			t.Errorf("%s: %q, want %q", tc.reply, h, tc.want)
		}
	}
}

func TestPreviousGateRefusal(t *testing.T) {
	const previous = `{"schema":1,"seen":{},"refused":{
 "object aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":{"object":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tag":"v1.0.0","key":"gates","depends_on":"object","signed":true,"why":"unreadable gates","when":"2026-10-24T05:59:55Z"},
 "object bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":{"object":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","tag":"v1.0.1","key":"version","depends_on":"object","signed":true,"why":"version disagrees","when":"2026-10-24T05:59:55Z"}
 },"rev_refused":{},"revoked":null,"history":null}`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(previous), 0600); err != nil {
		t.Fatal(err)
	}
	f := newReleaseFixture(t)
	st, note, err := loadState(dir)
	if err != nil || note != "" {
		t.Fatal(note, err)
	}
	for _, tc := range []struct{ name, obj, reason string }{
		{"v1.0.0", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "gates"},
		{"v1.0.1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "version"},
	} {
		tag := remoteTag{Name: tc.name, Obj: tc.obj}
		if _, ok := f.keptRefusal(st.Refused, tag, st.revocations()); ok {
			t.Errorf("%s would never be rechecked", tc.name)
		}
		f.keep(st.Refused, tag, refusePermanent(tc.reason, "still invalid"), st.revocations(), true)
	}
	if err := st.save(dir); err != nil {
		t.Fatal(err)
	}
	st, note, err = loadState(dir)
	if err != nil || note != "" || len(st.Refused) != 2 {
		t.Fatal(note, err)
	}
	for key, c := range st.Refused {
		tag := remoteTag{Name: c.Tag, Obj: c.Obj}
		if got, ok := f.keptRefusal(st.Refused, tag, st.revocations()); !ok || !f.stillHolds(key, c) || !got.Signed || got.Why != "still invalid" {
			t.Errorf("forgot new refusal for %v", tag)
		}
	}
}
