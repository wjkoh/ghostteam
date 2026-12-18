FROM mcr.microsoft.com/playwright:v1.52.0-noble

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg \
    gcc \
    libc6-dev \
    git \
    jq \
    curl \
    openssl \
    python3 \
    ca-certificates \
  && rm -rf /var/lib/apt/lists/*

# Install Go 1.26.2 toolchain and buf CLI + Go protobuf/Connect plugins so agent tasks run go vet, go test -race, and buf generate natively.
RUN curl -fsSL https://go.dev/dl/go1.26.2.linux-amd64.tar.gz | tar -C /usr/local -xzf - \
  && curl -fsSL https://github.com/bufbuild/buf/releases/download/v1.54.0/buf-Linux-x86_64 -o /usr/local/bin/buf \
  && chmod 0755 /usr/local/bin/buf
ENV GOPATH="/go"
ENV GOCACHE="/root/.cache/go-build"
ENV PATH="/go/bin:/usr/local/go/bin:${PATH}"
ENV CGO_ENABLED=0
RUN go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12 \
  && go install connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.21.1

# Pre-warm Go stdlib (-race + static) and core module caches so cold PR containers run go test -race in seconds.
RUN mkdir -p /tmp/gowarm /go/pkg/mod /root/.cache/go-build && cd /tmp/gowarm \
  && printf 'module gowarm\ngo 1.26.2\n' > go.mod \
  && printf 'package main\nimport (_ "github.com/google/uuid"; _ "modernc.org/sqlite")\nfunc main() {}\n' > main.go \
  && go get github.com/google/uuid@v1.6.0 modernc.org/sqlite@v1.63.0 \
  && CGO_ENABLED=1 go install -race std \
  && CGO_ENABLED=1 go test -race ./... \
  && CGO_ENABLED=0 go build ./... \
  && rm -rf /tmp/gowarm

RUN mkdir -p /opt/pw && cd /opt/pw && npm init -y >/dev/null 2>&1 && npm install --no-audit --no-fund playwright@1.52.0 >/dev/null 2>&1
ENV NODE_PATH=/opt/pw/node_modules

WORKDIR /workspace
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
COPY agent_runner.py /usr/local/bin/agent_runner.py
RUN chmod 0755 /usr/local/bin/entrypoint.sh /usr/local/bin/agent_runner.py

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
