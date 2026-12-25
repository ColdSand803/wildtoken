# ── 控制台构建阶段 ───────────────────────────────────────────────────────────
# 控制台由 /console 提供。放在这里构建，部署仍然只要一条
# `docker compose up -d --build`；static/ 下共用的 CSS、字体和主题包原样复制。
FROM node:24-bookworm-slim AS console-builder

WORKDIR /web

# 先拷锁文件：依赖清单没变时，安装这一步直接用缓存。
COPY web/package.json web/package-lock.json ./
RUN npm ci

COPY web/ ./
RUN npm run build

# ── 构建阶段 ─────────────────────────────────────────────────────────────────
FROM golang:1.25-bookworm AS builder

WORKDIR /src

# 只改应用源码时，模块下载走缓存。
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY skills ./skills

# 不开 CGO：SQLite 驱动是纯 Go 实现，运行镜像不需要 SQLite 库，二进制也不挑
# glibc 版本。
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/wildtoken ./cmd/wildtoken \
    && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/wildtokenctl ./cmd/wildtokenctl

# ── 运行阶段 ─────────────────────────────────────────────────────────────────
FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        locales \
        tzdata \
    && sed -i 's/^# \(en_US.UTF-8 UTF-8\)/\1/' /etc/locale.gen \
    && locale-gen \
    && ln -snf /usr/share/zoneinfo/Asia/Singapore /etc/localtime \
    && echo 'Asia/Singapore' > /etc/timezone \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=builder /out/wildtoken /usr/local/bin/wildtoken
COPY --from=builder /out/wildtokenctl /usr/local/bin/wildtokenctl
COPY static ./static
COPY config ./config

# React 控制台的构建产物。镜像里少了它 /console 就打不开，所以无条件复制。
COPY --from=console-builder /web/dist ./web/dist

# 主题只在运行时用到，放在最后复制，改主题不会让编译缓存失效。
COPY themes ./themes

ENV APP__SERVER__HOST=0.0.0.0 \
    APP__SERVER__PORT=3100 \
    DATABASE_URL=sqlite:/data/wildtoken.db?mode=rwc \
    WILDTOKEN_IMAGE_DIR=/data/images \
    WILDTOKEN_BACKUP_DIR=/data/backups \
    WILDTOKEN_LOG=info \
    LANG=en_US.UTF-8 \
    LANGUAGE=en_US:en \
    LC_ALL=en_US.UTF-8 \
    TZ=Asia/Singapore

VOLUME ["/data"]
EXPOSE 3100

CMD ["wildtoken"]
