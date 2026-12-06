module github.com/qtopie/antigravity-sdk-go/cmd/cosmos-star-plugin

go 1.26.0

require (
	github.com/qtopie/antigravity-sdk-go v0.0.0
	github.com/qtopie/cosmos-plugin-sdk v0.1.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/fatih/color v1.13.0 // indirect
	github.com/golang/protobuf v1.5.4 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/hashicorp/go-hclog v1.6.3 // indirect
	github.com/hashicorp/go-plugin v1.8.0 // indirect
	github.com/hashicorp/yamux v0.1.2 // indirect
	github.com/mattn/go-colorable v0.1.12 // indirect
	github.com/mattn/go-isatty v0.0.17 // indirect
	github.com/oklog/run v1.1.0 // indirect
	golang.org/x/net v0.51.0 // indirect
	golang.org/x/sys v0.42.0 // indirect
	golang.org/x/text v0.34.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260226221140-a57be14db171 // indirect
	google.golang.org/grpc v1.81.1 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

// Local development wiring; remove before publishing.
replace github.com/qtopie/antigravity-sdk-go => ../..

replace github.com/qtopie/cosmos-plugin-sdk => ../../../cosmos-plugin-sdk
