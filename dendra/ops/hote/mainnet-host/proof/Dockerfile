# Build with the repository root as the context.
FROM golang:1.26.12-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9 AS build
ENV GOTOOLCHAIN=go1.26.12
ARG VERSION=dev
WORKDIR /chain
COPY chain/ /chain/
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.version=${VERSION}" -o /out/dendra-proof ./cmd/dendra-proof

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/dendra-proof /usr/local/bin/dendra-proof
USER 10010:10010
ENV GOMEMLIMIT=240MiB
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/dendra-proof"]
