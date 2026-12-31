package cli

import (
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hatchet-dev/hatchet/pkg/encryption"
)

var (
	encryptionKeyDir        string
	cloudKMSCredentialsPath string
	cloudKMSKeyURI          string
	jwtAlgorithm            string
)

var keysetCmd = &cobra.Command{
	Use:   "keyset",
	Short: "command for managing keysets.",
}

var keysetCreateLocalKeysetsCmd = &cobra.Command{
	Use:   "create-local-keys",
	Short: "create a new local master keyset and JWT public/private keyset.",
	Run: func(cmd *cobra.Command, args []string) {
		err := runCreateLocalKeysets()

		if err != nil {
			log.Printf("Fatal: could not run [keyset create-local-keys] command: %v", err)
			os.Exit(1)
		}
	},
}

var keysetCreateCloudKMSJWTCmd = &cobra.Command{
	Use:   "create-cloudkms-jwt",
	Short: "create a new JWT keyset encrypted by a remote CloudKMS repository.",
	Run: func(cmd *cobra.Command, args []string) {
		err := runCreateCloudKMSJWTKeyset()

		if err != nil {
			log.Printf("Fatal: could not run [keyset create-cloudkms-jwt] command: %v", err)
			os.Exit(1)
		}
	},
}

var keysetMergePublicCmd = &cobra.Command{
	Use:   "merge-public-jwt <keyset-file> <keyset-file>...",
	Short: "merge unencrypted public JWT keysets, so verifiers accept both keys during a signing key rotation.",
	Args:  cobra.MinimumNArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		err := runMergePublicJWTKeysets(args)

		if err != nil {
			log.Printf("Fatal: could not run [keyset merge-public-jwt] command: %v", err)
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.AddCommand(keysetCmd)
	keysetCmd.AddCommand(keysetMergePublicCmd)
	keysetCmd.AddCommand(keysetCreateLocalKeysetsCmd)
	keysetCmd.AddCommand(keysetCreateCloudKMSJWTCmd)

	keysetCmd.PersistentFlags().StringVar(
		&encryptionKeyDir,
		"key-dir",
		"",
		"if storing keys on disk, path to the directory where encryption keys should be stored",
	)

	keysetCreateCloudKMSJWTCmd.PersistentFlags().StringVar(
		&cloudKMSCredentialsPath,
		"credentials",
		"",
		"path to the JSON credentials file for the CloudKMS repository",
	)

	keysetCreateCloudKMSJWTCmd.PersistentFlags().StringVar(
		&cloudKMSKeyURI,
		"key-uri",
		"",
		"URI of the key in the CloudKMS repository",
	)

	keysetCreateCloudKMSJWTCmd.PersistentFlags().StringVar(
		&jwtAlgorithm,
		"algorithm",
		string(encryption.JWTAlgorithmES256),
		"JWT signing algorithm, ES256 or ES384",
	)
}

func runCreateLocalKeysets() error {
	masterKeyBytes, privateEc256, publicEc256, insecurePublicHandleEc256, err := encryption.GenerateLocalKeys()

	if err != nil {
		return err
	}

	if encryptionKeyDir != "" {
		// we write these as .key files so that they're gitignored by default
		err = os.WriteFile(encryptionKeyDir+"/master.key", masterKeyBytes, 0600)

		if err != nil {
			return err
		}

		err = os.WriteFile(encryptionKeyDir+"/private_ec256.key", privateEc256, 0600)

		if err != nil {
			return err
		}

		err = os.WriteFile(encryptionKeyDir+"/public_ec256.key", publicEc256, 0600)

		if err != nil {
			return err
		}

		err = os.WriteFile(encryptionKeyDir+"/public_handle_unencrypted_ec256.key", insecurePublicHandleEc256, 0600)

		if err != nil {
			return err
		}
	} else {
		fmt.Println("Master Key Bytes:")
		fmt.Println(string(masterKeyBytes))

		fmt.Println("Private EC256 Keyset:")
		fmt.Println(string(privateEc256))

		fmt.Println("Public EC256 Keyset:")
		fmt.Println(string(publicEc256))

		fmt.Println("Insecure Public Handle EC256 Keyset:")
		fmt.Println(string(insecurePublicHandleEc256))
	}

	return nil
}

func runCreateCloudKMSJWTKeyset() error {
	if cloudKMSCredentialsPath == "" {
		return fmt.Errorf("missing required flag --credentials")
	}

	if cloudKMSKeyURI == "" {
		return fmt.Errorf("missing required flag --key-uri")
	}

	credentials, err := os.ReadFile(cloudKMSCredentialsPath)

	if err != nil {
		return err
	}

	algorithm := encryption.JWTAlgorithm(jwtAlgorithm)

	private, public, insecurePublicHandle, err := encryption.GenerateJWTKeysetsFromCloudKMSWithAlgorithm(cloudKMSKeyURI, credentials, algorithm)

	if err != nil {
		return err
	}

	curve := "ec256"

	if algorithm == encryption.JWTAlgorithmES384 {
		curve = "ec384"
	}

	if encryptionKeyDir != "" {
		// we write these as .key files so that they're gitignored by default
		err = os.WriteFile(encryptionKeyDir+"/private_"+curve+".key", private, 0600) // #nosec G703 -- encryptionKeyDir is an operator-supplied CLI flag for this local admin tool, not remote input

		if err != nil {
			return err
		}

		err = os.WriteFile(encryptionKeyDir+"/public_"+curve+".key", public, 0600) // #nosec G703 -- encryptionKeyDir is an operator-supplied CLI flag for this local admin tool, not remote input

		if err != nil {
			return err
		}

		err = os.WriteFile(encryptionKeyDir+"/public_handle_unencrypted_"+curve+".key", insecurePublicHandle, 0600) // #nosec G703 -- encryptionKeyDir is an operator-supplied CLI flag for this local admin tool, not remote input

		if err != nil {
			return err
		}
	} else {
		fmt.Printf("Private %s Keyset:\n", strings.ToUpper(curve))
		fmt.Println(string(private))

		fmt.Printf("Public %s Keyset:\n", strings.ToUpper(curve))
		fmt.Println(string(public))

		fmt.Printf("Insecure Public Handle %s Keyset:\n", strings.ToUpper(curve))
		fmt.Println(string(insecurePublicHandle))
	}

	return nil
}

func runMergePublicJWTKeysets(paths []string) error {
	keysets := make([][]byte, 0, len(paths))

	for _, path := range paths {
		contents, err := os.ReadFile(path)

		if err != nil {
			return err
		}

		keysets = append(keysets, contents)
	}

	merged, err := encryption.MergePublicJWTKeysets(keysets...)

	if err != nil {
		return err
	}

	fmt.Println(string(merged))

	return nil
}
