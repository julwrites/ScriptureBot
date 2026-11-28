package secrets

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/joho/godotenv"
	"google.golang.org/api/option"
)

const bundleSecretName = "SCRIPTUREBOT_SECRETS"

// SecretsData holds all the secrets for the application.
type SecretsData struct {
	TELEGRAM_ID       string
	TELEGRAM_ADMIN_ID string
	PROJECT_ID        string
	// Add other secrets here as needed
}

var (
	cache        sync.Map
	bundleMu     sync.Mutex
	bundleLoaded bool
)

func init() {
	LoadAndLog()
}

// ResetCache clears the secrets cache.
// This is primarily for testing purposes to ensure environment variable changes are picked up.
func ResetCache() {
	cache.Range(func(key, value interface{}) bool {
		cache.Delete(key)
		return true
	})
	bundleMu.Lock()
	bundleLoaded = false
	bundleMu.Unlock()
}

// LoadAndLog loads environment variables from a .env file (if present) and logs
// the status of the GCLOUD_PROJECT_ID.
func LoadAndLog() {
	err := godotenv.Overload()
	if err != nil {
		log.Println("No .env file found, using environment variables.")
	}
	if projectID, ok := os.LookupEnv("GCLOUD_PROJECT_ID"); ok {
		log.Printf("GCLOUD_PROJECT_ID is set: %s", projectID)
	} else {
		log.Println("GCLOUD_PROJECT_ID is not set. Assuming local development.")
	}
}

// LoadSecrets populates the SecretsData struct by fetching secrets.
func LoadSecrets() (SecretsData, error) {
	projectID := os.Getenv("GCLOUD_PROJECT_ID")

	var secrets SecretsData
	secrets.PROJECT_ID = projectID

	var wg sync.WaitGroup
	var errs = make(chan error, 1) // Buffer to hold the first error

	// List of secret names to fetch
	secretNames := []string{"TELEGRAM_ID", "TELEGRAM_ADMIN_ID"} // Add other secret names here

	for _, secretName := range secretNames {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			value, err := Get(name)
			if err != nil {
				select {
				case errs <- fmt.Errorf("failed to load secret '%s': %v", name, err):
				default:
				}
				return
			}
			switch name {
			case "TELEGRAM_ID":
				secrets.TELEGRAM_ID = value
			case "TELEGRAM_ADMIN_ID":
				secrets.TELEGRAM_ADMIN_ID = value
			}
		}(secretName)
	}

	wg.Wait()
	close(errs)

	if err := <-errs; err != nil {
		return SecretsData{}, err
	}

	return secrets, nil
}


// loadBundleOnce loads an optional bundled JSON secret (SCRIPTUREBOT_SECRETS)
// from environment or Google Secret Manager and populates the cache.
// Consolidating secrets into one JSON secret reduces Secret Manager version costs.
func loadBundleOnce(projectID string) {
	bundleMu.Lock()
	defer bundleMu.Unlock()
	if bundleLoaded {
		return
	}
	bundleLoaded = true

	raw, ok := os.LookupEnv(bundleSecretName)
	if (!ok || raw == "") && projectID != "" {
		val, err := getFromSecretManager(projectID, bundleSecretName)
		if err != nil {
			return
		}
		raw = val
	}
	if raw == "" {
		return
	}

	var bundled map[string]string
	if err := json.Unmarshal([]byte(raw), &bundled); err != nil {
		log.Printf("Warning: failed to parse %s JSON bundle: %v", bundleSecretName, err)
		return
	}
	for k, v := range bundled {
		if v != "" {
			cache.Store(k, v)
		}
	}
	log.Printf("Loaded %d secrets from %s bundle", len(bundled), bundleSecretName)
}

// Get retrieves a secret.
// It prioritizes environment variables, then a bundled JSON secret (SCRIPTUREBOT_SECRETS),
// and finally individual secrets in Google Secret Manager.
// It caches the result to prevent repeated calls to Secret Manager.
func Get(secretName string) (string, error) {
	// Check cache first
	if val, ok := cache.Load(secretName); ok {
		return val.(string), nil
	}

	// Check environment variables first.
	// This allows overriding secrets for local development or testing.
	if value, ok := os.LookupEnv(secretName); ok {
		log.Printf("Loaded '%s' from environment", secretName)
		cache.Store(secretName, value)
		return value, nil
	}

	projectID, isCloudRun := os.LookupEnv("GCLOUD_PROJECT_ID")

	// Try bundled JSON secret (env or Secret Manager) to minimize Secret Manager costs.
	loadBundleOnce(projectID)
	if val, ok := cache.Load(secretName); ok {
		return val.(string), nil
	}

	if isCloudRun && projectID != "" {
		// Cloud environment: fall back to individual secret in Secret Manager.
		secretValue, err := getFromSecretManager(projectID, secretName)
		if err != nil {
			return "", fmt.Errorf("failed to get secret '%s' from Secret Manager: %v", secretName, err)
		}
		log.Printf("Loaded '%s' from Secret Manager", secretName)
		// Cache the successfully retrieved secret
		cache.Store(secretName, secretValue)
		return secretValue, nil
	}

	return "", fmt.Errorf("secret '%s' not found in environment variables", secretName)
}

func getFromSecretManager(projectID, secretName string) (string, error) {
	ctx := context.Background()

	var client *secretmanager.Client
	var err error

	if saKey, ok := os.LookupEnv("GCLOUD_SA_KEY"); ok && saKey != "" {
		// Authenticate with the service account key if provided
		client, err = secretmanager.NewClient(ctx, option.WithCredentialsJSON([]byte(saKey)))
	} else {
		// Fallback to Application Default Credentials (ADC)
		client, err = secretmanager.NewClient(ctx)
	}

	if err != nil {
		return "", fmt.Errorf("failed to create secret manager client: %v", err)
	}
	defer client.Close()

	name := fmt.Sprintf("projects/%s/secrets/%s/versions/latest", projectID, secretName)
	req := &secretmanagerpb.AccessSecretVersionRequest{
		Name: name,
	}

	result, err := client.AccessSecretVersion(ctx, req)
	if err != nil {
		return "", fmt.Errorf("failed to access secret version: %v", err)
	}

	return string(result.Payload.Data), nil
}
