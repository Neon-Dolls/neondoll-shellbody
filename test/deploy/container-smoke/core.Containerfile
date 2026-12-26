FROM docker.io/library/golang:1.25.0-bookworm
WORKDIR /src
COPY src/ .
RUN go build -p 2 -o /usr/local/bin/neondolld ./cmd/neondolld \
 && go build -p 2 -o /usr/local/bin/neondollctl ./cmd/neondollctl
COPY fixtures/ /smoke/
RUN go build -p 2 -o /usr/local/bin/smoke-support /smoke/support.go \
 && go build -p 2 -o /usr/local/bin/seed-pulse /smoke/seed-pulse.go
