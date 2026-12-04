# Stage 1: 构建 Inertia + Vue 3 + pf-ui 管理台 SPA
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

# Stage 3: 运行镜像（内嵌 /.platfarm/plugin.yaml 支持 OCI 自包含一键直装）
FROM alpine:3.20
RUN apk add --no-cache ca-certificates wget
COPY --from=build /out/server /server
COPY --from=build /out/contract-test /contract-test
COPY plugin.yaml /.platfarm/plugin.yaml
EXPOSE 8080
ENTRYPOINT ["/server"]
