FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY pkg pkg
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -o /aura ./cmd/aura

FROM alpine:3.23
RUN apk add --no-cache ca-certificates git tini && adduser -D -u 10001 aura && mkdir /workspace && chown aura:aura /workspace
COPY --from=build /aura /usr/local/bin/aura
USER 10001:10001
WORKDIR /workspace
ENV AURA_HIDE_LOGIN=1
EXPOSE 8790
ENTRYPOINT ["/sbin/tini","--","aura"]
CMD ["serve","--addr","0.0.0.0:8790"]
