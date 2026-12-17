FROM mcr.microsoft.com/playwright:v1.52.0-noble

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg \
    gcc \
    libc6-dev \
    git \
    jq \
    curl \
    python3 \
    ca-certificates \
  && rm -rf /var/lib/apt/lists/*

# Install Go 1.26.2 toolchain so self-improvement agent tasks can run go vet and go test -race natively.
RUN curl -fsSL https://go.dev/dl/go1.26.2.linux-amd64.tar.gz | tar -C /usr/local -xzf -
ENV PATH="/usr/local/go/bin:${PATH}"
ENV CGO_ENABLED=0

RUN mkdir -p /opt/pw && cd /opt/pw && npm init -y >/dev/null 2>&1 && npm install --no-audit --no-fund playwright@1.52.0 >/dev/null 2>&1
ENV NODE_PATH=/opt/pw/node_modules

WORKDIR /workspace
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
COPY agent_runner.py /usr/local/bin/agent_runner.py
RUN chmod 0755 /usr/local/bin/entrypoint.sh /usr/local/bin/agent_runner.py

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
