# Ballast in-cluster controller.
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/ballast-controller ./cmd/ballast-controller

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ballast-controller /ballast-controller
USER 65532:65532
ENTRYPOINT ["/ballast-controller"]
