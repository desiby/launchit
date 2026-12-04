# agentdesk: build with `launchit deploy agentdesk --dir apps/agentdesk`
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /agentdesk .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /agentdesk /agentdesk
ENV DATA_DIR=/data PORT=8080
EXPOSE 8080
ENTRYPOINT ["/agentdesk"]
