FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /story-data ./cmd/api

FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=build /story-data /story-data
COPY --from=build /src/migrations ./migrations
# The Cloud Run limit is 512 MiB. This makes the collector work harder near it
# instead of letting garbage from large responses reach it.
ENV GOMEMLIMIT=400MiB
ENTRYPOINT ["/story-data"]
