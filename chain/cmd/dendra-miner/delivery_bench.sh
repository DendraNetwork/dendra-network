#!/usr/bin/env bash
# Run the relay delivery, restart and cold-start regression tests against local doubles.
set -eu
cd "$(dirname "$0")/../.."
exec bash ../dendra/ops/heavy.sh go test -race -count=1 -v \
  -run '^(TestDelivery.*|TestColdLoadUsesInferenceTimeout|TestPassTakesNoJobOnARefusedModel|TestListingRejectsInvalidQueue|TestSigningFailureSendsNothing)$' \
  ./cmd/dendra-miner ./cmd/dendra-miner/internal/engine ./cmd/dendra-miner/internal/relay
