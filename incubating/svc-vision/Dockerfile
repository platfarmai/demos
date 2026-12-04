# 1) 构建前端（web/dist 供 go:embed）
FROM node:22-alpine AS web
ARG CN_MIRROR=1
WORKDIR /src/web
COPY web/package*.json ./
RUN if [ "$CN_MIRROR" = "1" ]; then npm config set registry https://registry.npmmirror.com; fi \
    && (npm ci || npm install)
COPY web/ ./
RUN npm run build

# 2) 构建 Go 二进制（含内嵌 web/dist + 契约测试）
FROM golang:1.26.10-alpine AS build
ARG CN_MIRROR=1
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn|https://proxy.golang.org|direct"; fi \
    && go mod tidy \
    && CGO_ENABLED=0 go build -o /out/server . \
    && CGO_ENABLED=0 go build -o /out/contract-test ./tests/contract

# 3) 运行镜像（ffmpeg/ffprobe + 时区 + wget 探活）
FROM alpine:3.20
ARG CN_MIRROR=1
RUN if [ "$CN_MIRROR" = "1" ]; then \
      sed -i 's/dl-cdn.alpinelinux.org/mirrors.tuna.tsinghua.edu.cn/g' /etc/apk/repositories; \
    fi \
    && apk add --no-cache ffmpeg wget tzdata \
    && mkdir -p /app/data /recordings
WORKDIR /app
COPY --from=build /out/server /server
COPY --from=build /out/contract-test /contract-test
COPY service.yaml /.platfarm/plugin.yaml
EXPOSE 8080
ENTRYPOINT ["/server"]
