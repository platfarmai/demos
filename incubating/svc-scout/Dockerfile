# Stage 1: 构建 Inertia + Vue 3 + pf-ui 情报采集与网页提纯控制台 SPA
FROM node:22-alpine AS web
ARG CN_MIRROR=1
WORKDIR /web
COPY web/package.json ./
RUN if [ "$CN_MIRROR" = "1" ]; then npm config set registry https://registry.npmmirror.com; fi \
    && npm install --no-audit --no-fund
COPY web/ ./
RUN npm run build

# Stage 2: 编译 Go 服务与契约测试
FROM golang:1.26.10-alpine AS build
ARG CN_MIRROR=1
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY . .
COPY --from=web /web/dist ./web/dist
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn,https://proxy.golang.org,direct"; fi \
    && go mod tidy \
    && CGO_ENABLED=0 go build -o /out/server . \
    && CGO_ENABLED=0 go build -o /out/contract-test ./tests/contract

# Stage 3: 自包含 OCI 插件镜像
FROM alpine:3.20
ARG CN_MIRROR=1
# CN_MIRROR=1: try domestic mirrors in order, then the default CDN.
RUN set -e; \
    MIRRORS="dl-cdn.alpinelinux.org"; \
    if [ "$CN_MIRROR" = "1" ]; then MIRRORS="mirrors.aliyun.com mirrors.ustc.edu.cn mirrors.tuna.tsinghua.edu.cn dl-cdn.alpinelinux.org"; fi; \
    cp /etc/apk/repositories /tmp/repositories.orig; \
    for m in $MIRRORS; do \
      sed "s/dl-cdn.alpinelinux.org/$m/g" /tmp/repositories.orig > /etc/apk/repositories; \
      if apk add --no-cache ca-certificates wget; then exit 0; fi; \
    done; \
    echo "all apk mirrors failed" >&2; exit 1
COPY --from=build /out/server /server
COPY --from=build /out/contract-test /contract-test
COPY plugin.yaml /.platfarm/plugin.yaml
EXPOSE 8080
ENTRYPOINT ["/server"]
