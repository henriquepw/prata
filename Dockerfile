FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY shared shared
COPY server server
RUN cd server && GOWORK=off CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X github.com/henriquepw/prata/server/internal/web/components/view/entrance.Version=$VERSION" -o /prata ./cmd/server

FROM gcr.io/distroless/static:nonroot
COPY --from=build /prata /prata
ENV PATH=/:$PATH
VOLUME /data
EXPOSE 8080
HEALTHCHECK CMD ["/prata", "healthcheck"]
ENTRYPOINT ["/prata"]
