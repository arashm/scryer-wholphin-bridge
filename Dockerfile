FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /bridge .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /bridge /bridge
EXPOSE 5055
ENTRYPOINT ["/bridge"]
