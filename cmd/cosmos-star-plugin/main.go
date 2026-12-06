package main

import (
	"log/slog"
	"os"

	"github.com/qtopie/cosmos-plugin-sdk/pluginsdk"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil).WithAttrs([]slog.Attr{slog.String("service", pluginID)})))
	pluginsdk.Serve(newAgentsPlugin())
}
