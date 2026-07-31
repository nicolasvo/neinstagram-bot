FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /instagram-bot .

FROM alpine:3.22
RUN apk add --no-cache ffmpeg python3 py3-pip \
    && pip install --no-cache-dir --break-system-packages yt-dlp gallery-dl
COPY --from=build /instagram-bot /usr/local/bin/instagram-bot
ENTRYPOINT ["instagram-bot"]
