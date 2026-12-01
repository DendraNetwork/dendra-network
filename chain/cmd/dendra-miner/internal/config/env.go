package config

import (
	"math"
	"os"
	"strconv"
)

// Env is the value of name, or fallback when it is not set. Set to "" is a value.
//
// The environment readers are the Python reference's own, kept while each port step still compares
// against it; the settings file (Load) replaces them one reader at a time.
func Env(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

// IntEnv is name as an integer, or fallback when it is absent or not an integer.
func IntEnv(name string, fallback int) int {
	n, err := strconv.Atoi(Env(name, strconv.Itoa(fallback)))
	if err != nil {
		return fallback
	}
	return n
}

// PositiveEnv is name as a finite positive number, or fallback.
func PositiveEnv(name string, fallback float64) float64 {
	v, err := strconv.ParseFloat(Env(name, ""), 64)
	if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}
