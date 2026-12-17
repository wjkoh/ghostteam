FROM mcr.microsoft.com/playwright:v1.52.0-noble

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg \
    git \
    jq \
    curl \
    python3 \
    ca-certificates \
  && rm -rf /var/lib/apt/lists/*

WORKDIR /workspace
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
COPY agent_runner.py /usr/local/bin/agent_runner.py
RUN chmod 0755 /usr/local/bin/entrypoint.sh /usr/local/bin/agent_runner.py

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
