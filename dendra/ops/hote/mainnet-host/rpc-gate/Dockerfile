# Built off the host and pinned by digest (dendra_host.sh image gate). The final image holds one static binary: no
# shell, no package manager, no dependency outside the Go standard library.
FROM golang:1.26.10-bookworm@sha256:632dff7351799a5a9954a48dc06670ade72ee44e8c351cdc0e5a57af2fea21af AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN rm -f *_test.go && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -buildid=' -o /dendra-rpc-gate .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /dendra-rpc-gate /dendra-rpc-gate
USER 10004:10004
ENTRYPOINT ["/dendra-rpc-gate"]
