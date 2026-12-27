FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/fjord-api ./cmd/api \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/fjord-mover ./cmd/mover

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/fjord-api /fjord-api
# The backup line runs this, from this same image, in pods of its own.
COPY --from=build /out/fjord-mover /fjord-mover
# The commit the image was built from; /api/v1/health reports it.
ARG VERSION=dev
ENV FJORD_VERSION=$VERSION
EXPOSE 8080
ENTRYPOINT ["/fjord-api"]
