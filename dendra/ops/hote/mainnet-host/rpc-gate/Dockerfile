# Built off the host and pinned by digest (dendra_host.sh image gate). The final image holds one static binary: no
# shell, no package manager, no dependency outside the Go standard library.
FROM golang:1.26.12-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9 AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN rm -f *_test.go && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -buildid=' -o /dendra-rpc-gate .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /dendra-rpc-gate /dendra-rpc-gate
USER 10004:10004
ENTRYPOINT ["/dendra-rpc-gate"]
