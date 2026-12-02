package main

import (
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The engine client lives in internal/engine since step 0 of G73.
type engine = enginepkg.Engine

func httpJSON(method, url string, body []byte, headers map[string]string, timeout time.Duration) ([]byte, int, error) {
	return wire.HTTPJSON(method, url, body, headers, timeout)
}
func intEnv(name string, fallback int) int              { return config.IntEnv(name, fallback) }
func positiveEnv(name string, fallback float64) float64 { return config.PositiveEnv(name, fallback) }
func featureEmbed(s string) string                      { return enginepkg.FeatureEmbed(s) }
func quantize(v []float64) (string, error)              { return enginepkg.Quantize(v) }
func (m *miner) weights() string                        { return m.engine.Weights(m.model) }
