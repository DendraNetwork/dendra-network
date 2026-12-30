package main

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
)

type engine = enginepkg.Engine

func intEnv(name string, fallback int) int              { return config.IntEnv(name, fallback) }
func positiveEnv(name string, fallback float64) float64 { return config.PositiveEnv(name, fallback) }
func (m *miner) weights() string                        { return m.engine.Weights(m.model) }
