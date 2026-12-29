package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/hatchet-dev/hatchet/sdks/go/features"
)

// > Verify the signature
func isFromHatchet(rawBody []byte, signatureHeader, signingSecret string) bool {
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write(rawBody)
	expected := hex.EncodeToString(mac.Sum(nil))

	return hmac.Equal([]byte(expected), []byte(signatureHeader))
}

// !!

// > Parse the payload
func handleOutboundWebhook(rawBody []byte) error {
	var payload features.OutboundWebhookPayload

	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return err
	}

	if failed, ok := payload.Data.(features.TaskFailedWebhookData); ok {
		fmt.Println(failed.TaskExternalID, failed.Reason)
	}

	return nil
}

// !!

func main() {
	signingSecret := os.Getenv("HATCHET_OUTBOUND_WEBHOOK_SECRET")

	http.HandleFunc("POST /hatchet-webhooks", func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "could not read body", http.StatusBadRequest)
			return
		}

		if !isFromHatchet(rawBody, r.Header.Get("X-Hatchet-Signature"), signingSecret) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		if err := handleOutboundWebhook(rawBody); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
		}
	})

	server := &http.Server{Addr: ":8000", ReadHeaderTimeout: 5 * time.Second}

	log.Fatal(server.ListenAndServe())
}
