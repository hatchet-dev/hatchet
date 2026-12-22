package main

import (
	"context"
	"log"
	"net"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

// > AWS KMS key provider
type AwsKmsKeyProvider struct {
	keyID string
	kms   *kms.Client
}

func NewAwsKmsKeyProvider(ctx context.Context, keyID string) (*AwsKmsKeyProvider, error) {
	// The SDK calls the key provider synchronously, so fail fast instead of
	// blocking the worker on the AWS SDK's default timeouts and retries.
	awsConfig, err := config.LoadDefaultConfig(ctx,
		config.WithHTTPClient(awshttp.NewBuildableClient().
			WithDialerOptions(func(dialer *net.Dialer) { dialer.Timeout = 2 * time.Second }).
			WithTimeout(4*time.Second),
		),
		config.WithRetryMode(aws.RetryModeStandard),
		config.WithRetryMaxAttempts(2),
	)
	if err != nil {
		return nil, err
	}

	return &AwsKmsKeyProvider{keyID: keyID, kms: kms.NewFromConfig(awsConfig)}, nil
}

func (p *AwsKmsKeyProvider) GenerateDataKey(_ string) (hatchet.DataKey, error) {
	response, err := p.kms.GenerateDataKey(context.Background(), &kms.GenerateDataKeyInput{
		KeyId:   aws.String(p.keyID),
		KeySpec: types.DataKeySpecAes256,
	})
	if err != nil {
		return hatchet.DataKey{}, err
	}

	// The response's KeyId is the ARN of the KMS key that wrapped the data key,
	// even if p.keyID is an alias.
	return hatchet.DataKey{
		KeyID:     aws.ToString(response.KeyId),
		Plaintext: response.Plaintext,
		Wrapped:   response.CiphertextBlob,
	}, nil
}

func (p *AwsKmsKeyProvider) UnwrapDataKey(keyID string, wrapped []byte) ([]byte, error) {
	response, err := p.kms.Decrypt(context.Background(), &kms.DecryptInput{
		KeyId:          aws.String(keyID),
		CiphertextBlob: wrapped,
	})
	if err != nil {
		return nil, err
	}

	return response.Plaintext, nil
}

// !!

func main() {
	// > Client with AWS KMS
	keyProvider, err := NewAwsKmsKeyProvider(context.Background(), os.Getenv("HATCHET_PAYLOAD_KMS_KEY_ID"))
	if err != nil {
		log.Fatalf("failed to create AWS KMS key provider: %v", err)
	}

	client, err := hatchet.NewClient(hatchet.WithPayloadEncryptor(hatchet.NewPayloadEncryptor(keyProvider)))
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}
	// !!

	_ = client
}
