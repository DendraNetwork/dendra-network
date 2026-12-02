package main

import (
	"crypto/ed25519"
	"testing"
)

// The signed revocations image-pin reads from the kit's clone (G33, R115; follow-up release-signee-s10): real git
// repositories, real tag objects, signed as the release key signs a revocation.

// pinRevTag is the raw object of an annotated tag revoke-<n> naming items ("tag:<vX.Y.Z>", "key:<fingerprint>"),
// signed by signer under the namespace git.
func pinRevTag(t *testing.T, name string, items []string, signer ed25519.PrivateKey) []byte {
	t.Helper()
	st, err := formatRevocation(name, items)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fabricatedTag(signer, name, testCommit, st)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// withSecondKey names a second key in the kit's signers file and hands it to f.
func withSecondKey(f func(r *pinRelease, k2 testKey)) func(*pinRelease) {
	return func(r *pinRelease) {
		k2 := newTestKey(r.t, r.dir, "second")
		r.signers += signersLine("second@dendranetwork.com", "git,dendra-release", k2) + "\n"
		f(r, k2)
	}
}

func TestImagePinRevocations(t *testing.T) {
	revs := func(list ...func(r *pinRelease) pinRev) func(*pinRelease) {
		return func(r *pinRelease) {
			for _, f := range list {
				r.revs = append(r.revs, f(r))
			}
		}
	}
	byRelease := func(name string, items ...string) func(r *pinRelease) pinRev {
		return func(r *pinRelease) pinRev { return pinRev{name: name, raw: pinRevTag(r.t, name, items, r.key.Priv)} }
	}
	args := pinArgs("--file", "miner-go-image.txt")
	cases := []pinCase{
		{name: "ok/no_revocation", args: args, out: pinMinerGoRef + "\n"},
		{name: "ok/another_tag_revoked", prep: revs(byRelease("revoke-1", "tag:v9.9.9")), args: args, out: pinMinerGoRef + "\n"},
		{name: "refused/this_tag_revoked", prep: revs(byRelease("revoke-1", "tag:"+pinTag)), args: args,
			code: codeRefused, why: "the release v1.2.3 is revoked by the signed revocation revoke-1", noFetch: true},
		{name: "refused/this_tag_revoked_among_others", prep: revs(byRelease("revoke-1", "tag:v9.9.9"), byRelease("revoke-2", "tag:v1.0.0", "tag:"+pinTag)),
			args: args, code: codeRefused, why: "revoked by the signed revocation revoke-2", noFetch: true},
		{name: "refused/signing_key_revoked", prep: func(r *pinRelease) {
			r.revs = append(r.revs, pinRev{name: "revoke-1", raw: pinRevTag(r.t, "revoke-1", []string{"key:" + r.key.FP}, r.key.Priv)})
		}, args: args, code: codeRefused, why: "which the signed revocation revoke-1 of the clone"},

		// Revocations that are not followed: no signature of a key of the file, not annotated, a header that
		// names another tag, a name this tool does not read. The pin stands.
		{name: "ok/revocation_by_an_unknown_key", prep: func(r *pinRelease) {
			stranger := newTestKey(r.t, r.dir, "stranger")
			r.revs = append(r.revs, pinRev{name: "revoke-1", raw: pinRevTag(r.t, "revoke-1", []string{"tag:" + pinTag}, stranger.Priv)})
		}, args: args, out: pinMinerGoRef + "\n"},
		{name: "ok/revocation_lightweight", prep: func(r *pinRelease) {
			r.revs = append(r.revs, pinRev{name: "revoke-1", raw: []byte("tag: " + pinTag + "\n"), blob: true})
		}, args: args, out: pinMinerGoRef + "\n"},
		{name: "ok/revocation_header_names_another", prep: func(r *pinRelease) {
			r.revs = append(r.revs, pinRev{name: "revoke-1", raw: pinRevTag(r.t, "revoke-2", []string{"tag:" + pinTag}, r.key.Priv)})
		}, args: args, out: pinMinerGoRef + "\n"},
		{name: "ok/revocation_name_not_read", prep: func(r *pinRelease) {
			r.revs = append(r.revs, pinRev{name: "revoke-01", raw: pinRevTag(r.t, "revoke-1", []string{"tag:" + pinTag}, r.key.Priv)})
		}, args: args, out: pinMinerGoRef + "\n"},

		// The order of the numbers: a key retired by an earlier revocation revokes nothing after it, and 2 comes
		// before 10 (a sort by text would read revoke-10 first and follow it).
		{name: "ok/revocation_by_a_key_retired_before", prep: withSecondKey(func(r *pinRelease, k2 testKey) {
			r.revs = append(r.revs,
				pinRev{name: "revoke-1", raw: pinRevTag(r.t, "revoke-1", []string{"key:" + k2.FP}, r.key.Priv)},
				pinRev{name: "revoke-2", raw: pinRevTag(r.t, "revoke-2", []string{"tag:" + pinTag}, k2.Priv)})
		}), args: args, out: pinMinerGoRef + "\n"},
		{name: "ok/revocations_in_the_order_of_their_number", prep: withSecondKey(func(r *pinRelease, k2 testKey) {
			r.revs = append(r.revs,
				pinRev{name: "revoke-2", raw: pinRevTag(r.t, "revoke-2", []string{"key:" + k2.FP}, r.key.Priv)},
				pinRev{name: "revoke-10", raw: pinRevTag(r.t, "revoke-10", []string{"tag:" + pinTag}, k2.Priv)})
		}), args: args, out: pinMinerGoRef + "\n"},
		{name: "refused/revocation_by_the_second_key", prep: withSecondKey(func(r *pinRelease, k2 testKey) {
			r.revs = append(r.revs, pinRev{name: "revoke-1", raw: pinRevTag(r.t, "revoke-1", []string{"tag:" + pinTag}, k2.Priv)})
		}), args: args, code: codeRefused, why: "revoked by the signed revocation revoke-1", noFetch: true},

		// The clone.
		{name: "unmeasured/kit_not_a_clone", prep: func(r *pinRelease) { r.noGit = true }, args: args,
			code: codeUnmeasured, why: "is not the root of a git clone", noFetch: true},
		{name: "unmeasured/kit_inside_a_clone", prep: func(r *pinRelease) { r.kitInside = true }, args: args,
			code: codeUnmeasured, why: "is not the root of a git clone", noFetch: true},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.name] {
			t.Fatalf("case %s is named twice", c.name)
		}
		seen[c.name] = true
		t.Run(c.name, func(t *testing.T) { runPinCase(t, c) })
	}
}
