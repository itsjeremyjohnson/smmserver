module github.com/PretendoNetwork/super-mario-maker

go 1.26.0

require (
	github.com/PretendoNetwork/grpc/go v0.0.0-20260801122926-a632ab44588d
	github.com/PretendoNetwork/nex-go/v2 v2.1.3
	github.com/PretendoNetwork/nex-protocols-common-go/v2 v2.4.0
	github.com/PretendoNetwork/nex-protocols-go/v2 v2.2.1
	github.com/PretendoNetwork/plogger-go v1.1.0
	github.com/joho/godotenv v1.5.1
	github.com/klauspost/compress v1.18.0
	github.com/minio/minio-go/v7 v7.0.90
	google.golang.org/grpc v1.70.0
	modernc.org/sqlite v1.62.0
)

require (
	github.com/dolthub/maphash v0.1.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/fatih/color v1.18.0 // indirect
	github.com/go-ini/ini v1.67.0 // indirect
	github.com/goccy/go-json v0.10.5 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jwalton/go-supportscolor v1.2.0 // indirect
	github.com/klauspost/cpuid/v2 v2.2.10 // indirect
	github.com/lxzan/gws v1.8.8 // indirect
	github.com/mattn/go-colorable v0.1.14 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/minio/crc64nvme v1.0.1 // indirect
	github.com/minio/md5-simd v1.1.2 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/rasky/go-lzo v0.0.0-20200203143853-96a758eda86e // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/rs/xid v1.6.0 // indirect
	github.com/superwhiskers/crunch/v3 v3.5.7 // indirect
	github.com/ulikunitz/xz v0.5.18 // indirect
	golang.org/x/crypto v0.37.0 // indirect
	golang.org/x/exp v0.0.0-20250408133849-7e4ce0ab07d0 // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/net v0.39.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/term v0.31.0 // indirect
	golang.org/x/text v0.24.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20250204164813-702378808489 // indirect
	google.golang.org/protobuf v1.36.4 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

// A copy of plogger-go with one addition (a filter on every log message, see third_party/plogger-go/logger.go)
replace github.com/PretendoNetwork/plogger-go => ./third_party/plogger-go
