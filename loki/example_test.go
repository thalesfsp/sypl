package loki_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/thalesfsp/sypl/loki/v2"
	"github.com/thalesfsp/sypl/v2"
	"github.com/thalesfsp/sypl/v2/level"
)

// Ships logs to a Loki push endpoint - here a stand-in receiver; in
// production, e.g. Grafana Alloy's `loki.source.api` on loopback.
func ExampleOutput() {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, _ := gzip.NewReader(r.Body)

		var push struct {
			Streams []struct {
				Stream map[string]string `json:"stream"`
				Values [][2]string       `json:"values"`
			} `json:"streams"`
		}

		_ = json.NewDecoder(zr).Decode(&push)

		for _, s := range push.Streams {
			fmt.Printf("service=%s level=%s lines=%d\n", s.Stream["service"], s.Stream["level"], len(s.Values))
		}

		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	logger := sypl.New("checkout", loki.Output(loki.Config{
		URL:     receiver.URL,
		Service: "checkout-api",
	}, level.Info))

	logger.Infoln("order placed")
	logger.Errorln("payment declined")

	// Close flushes what is buffered - bounded by WithCloseTimeout.
	_ = logger.Close()

	// Output:
	// service=checkout-api level=error lines=1
	// service=checkout-api level=info lines=1
}
