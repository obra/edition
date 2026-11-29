# syntax=docker/dockerfile:1

FROM node:22-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM golang:1.26-alpine AS build
ENV GOTOOLCHAIN=auto
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -tags embed -o /out/edition ./cmd/edition

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S edition \
    && adduser -S -G edition edition \
    && mkdir /data \
    && chown edition:edition /data
COPY --from=build /out/edition /usr/local/bin/edition
USER edition
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/edition"]
CMD ["serve"]
