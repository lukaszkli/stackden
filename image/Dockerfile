FROM ubuntu:24.04

ARG DOCKER_VERSION=5:29.10.2-1~ubuntu.24.04~noble
ARG CONTAINERD_VERSION=2.4.3-1~ubuntu.24.04~noble
ARG BUILDX_VERSION=0.39.1-1~ubuntu.24.04~noble
ARG COMPOSE_VERSION=5.8.1-1~ubuntu.24.04~noble
ARG NODE_VERSION=v26.15.1

RUN export DEBIAN_FRONTEND=noninteractive \
 && apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
      > /etc/apt/sources.list.d/docker.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      docker-ce="$DOCKER_VERSION" docker-ce-cli="$DOCKER_VERSION" containerd.io="$CONTAINERD_VERSION" \
      docker-buildx-plugin="$BUILDX_VERSION" docker-compose-plugin="$COMPOSE_VERSION" \
      git iproute2 iptables jq less libatomic1 make nano openssh-client procps python3 python3-venv ripgrep rsync sudo \
      unzip xz-utils \
 && rm -rf /var/lib/apt/lists/*

RUN case "$(dpkg --print-architecture)" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) exit 1 ;; esac \
 && file="node-$NODE_VERSION-linux-$arch.tar.xz" \
 && cd /tmp \
 && curl -fsSLO "https://nodejs.org/dist/$NODE_VERSION/$file" \
 && curl -fsSL "https://nodejs.org/dist/$NODE_VERSION/SHASUMS256.txt" | grep " $file\$" | sha256sum --check --quiet \
 && tar -xJf "$file" -C /usr/local --strip-components=1 --no-same-owner \
      --exclude='*/CHANGELOG.md' --exclude='*/README.md' --exclude='*/include' \
 && rm "$file" \
 && npm install --global --no-fund --no-audit corepack \
 && corepack enable \
 && rm -rf /root/.npm

# The base image has a user with uid 1000 already. "dev" takes its place and gets
# the uid of the person on the host when a den starts.
RUN userdel --remove ubuntu \
 && useradd --create-home --uid 1000 --shell /bin/bash --groups docker dev \
 && printf '%s\n' 'dev ALL=(ALL) NOPASSWD:ALL' 'Defaults env_keep += "STACKDEN_DIR STACKDEN_PROJECT"' > /etc/sudoers.d/dev \
 && echo 'export PATH=/home/dev/.local/bin:$PATH' > /etc/profile.d/stackden.sh \
 && install -d -o dev -g dev /home/dev/.local /home/dev/.local/bin \
 && mkdir -p /usr/local/lib/docker/cli-plugins \
 && ln -s /usr/local/bin/stackden /usr/local/lib/docker/cli-plugins/docker-compose

# Global npm packages go to the home volume, so they outlive the container.
ENV LANG=C.UTF-8 \
    NPM_CONFIG_PREFIX=/home/dev/.local \
    PATH=/home/dev/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

COPY daemon.json /etc/docker/daemon.json
COPY agent.md /etc/claude-code/CLAUDE.md

ARG TARGETPLATFORM
COPY $TARGETPLATFORM/stackden /usr/local/bin/stackden
LABEL org.opencontainers.image.source=https://github.com/lukaszkli/stackden
ENTRYPOINT ["/usr/local/bin/stackden"]
