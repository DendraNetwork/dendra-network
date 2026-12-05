# The accounts service image (G174): dendra-accounts and the dendrad it signs and reads the chain through, two static
# binaries on an empty base: no shell, no package manager. The service sends with `dendrad tx bank send`
# (chain/cmd/dendra-accounts/chain.go), so the client binary is part of the image, as in docker/Dockerfile.gateway-go.
# Build context = repository root:
#   docker build -f dendra/ops/hote/mainnet-host/accounts/Dockerfile -t <registry>/dendra-accounts:<version> .
#   (optionally --build-arg VERSION="$(git describe --tags --match 'v[0-9]*' --always)" --build-arg COMMIT="$(git rev-parse HEAD)")
# Built off the host and pinned by digest in /etc/dendra-host/accounts.env, it runs under compose.yml beside this file.
# The same image carries dendra-workload, the project's client (workload.yml, its own entrypoint and uid 10008).
#
# The base is the digest of the multi-platform index that docker/Dockerfile.gateway-go pins, and the compiler is the
# one the `toolchain` directive of chain/go.mod names: nothing is downloaded at build time beyond the modules.

FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS build

ENV GOTOOLCHAIN=go1.26.11
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /chain
COPY chain/ /chain/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.version=${VERSION}" -o /out/dendra-accounts ./cmd/dendra-accounts
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.version=${VERSION}" -o /out/dendra-workload ./cmd/dendra-accounts/client
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false \
      -ldflags "-X github.com/cosmos/cosmos-sdk/version.Name=dendra \
                -X github.com/cosmos/cosmos-sdk/version.AppName=dendrad \
                -X github.com/cosmos/cosmos-sdk/version.Version=${VERSION} \
                -X github.com/cosmos/cosmos-sdk/version.Commit=${COMMIT}" \
      -o /out/dendrad ./cmd/dendrad

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/dendra-accounts /usr/local/bin/dendra-accounts
COPY --from=build /out/dendra-workload /usr/local/bin/dendra-workload
COPY --from=build /out/dendrad /usr/local/bin/dendrad
# The uid of the accounts service on the mainnet host, apart from the node's, the bot's, the validator's, the gate's,
# the relay's and the gateway's (10001 to 10006). Its keyring folder is mounted read-only; its ledger is the host's
# /srv/dendra/accounts/data, owned by this uid.
USER 10007:10007
ENV PATH=/usr/local/bin
EXPOSE 8661
ENTRYPOINT ["/usr/local/bin/dendra-accounts"]
