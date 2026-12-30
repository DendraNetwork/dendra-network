package mesh

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
)

// A witness is known by the key in the signed network file. A server in between can show a certificate that a public
// authority issued, another identity, or a chain that ends with the declared one: a node sends it nothing.
func TestWitnessIsKnownByItsDeclaredKey(t *testing.T) {
	declared, other := ed25519.GenPrivKey(), ed25519.GenPrivKey()
	own, err := Certificate(declared)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := Certificate(other)
	if err != nil {
		t.Fatal(err)
	}
	chain := foreign
	chain.Certificate = [][]byte{foreign.Certificate[0], own.Certificate[0]}
	for _, tc := range []struct {
		name string
		cert *tls.Certificate
		max  uint16
		want bool
	}{
		{"declared", &own, 0, true},
		{"another identity", &foreign, 0, false},
		{"another identity followed by the declared one", &chain, 0, false},
		{"an ordinary certificate", nil, 0, false},
		{"an older protocol", &own, tls.VersionTLS12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
				asked = true
				var req request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				now := time.Now().Unix()
				_ = json.NewEncoder(out).Encode(signReply(declared, Reply{Request: req.Observation, Version: 1, State: Verified, Issued: now, Expires: now + lifetime}))
			}))
			server.TLS = &tls.Config{MaxVersion: tc.max}
			if tc.cert != nil {
				server.TLS.Certificates = []tls.Certificate{*tc.cert}
			}
			server.StartTLS()
			defer server.Close()
			endpoint := fmt.Sprintf("%s/mesh#%x", server.URL, declared.PubKey().Bytes())
			_, pub, err := Endpoint(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			client := witnessClient("tcp", pub)
			// Trusting the server's own authority must not open a second way in.
			if roots := server.Client().Transport.(*http.Transport).TLSClientConfig; tc.cert == nil {
				client.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots.RootCAs
			}
			key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
			o := Observation{ID: string(key.ID()), Chain: "dendra", Address: "192.0.2.1:26656", At: time.Now().Unix(), Nonce: "00112233445566778899aabbccddeeff", Peers: map[string]bool{}}
			_, err = ask(context.Background(), client, endpoint, key, o)
			if (err == nil) != tc.want || asked != tc.want {
				t.Fatalf("answer %v, observation sent %t, want accepted %t", err, asked, tc.want)
			}
		})
	}
	if _, err := Certificate(nil); err == nil {
		t.Fatal("an empty identity gave a certificate")
	}
}
