package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type PartnerKey struct {
	Slug string
	Key  string
}

type WebhookConfig struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

type ONDC struct {
	Enabled             bool
	SubscriberID        string
	SubscriberURL       string
	UniqueKeyID         string
	SigningPrivateKey   string
	SigningPublicKey    string
	EncryptionPrivate   string
	EncryptionPublic    string
	ONDCPublicKey       string
	RegistryURL         string
	Domain              string
	CityCode            string
	CountryCode         string
	CoreVersion         string
	SignatureTTLSeconds int
	SiteVerification    string
}

type Config struct {
	Env         string
	Port        string
	Role        string
	DatabaseURL string
	DBPooled    bool
	AutoMigrate bool
	RedisURL    string
	CronSecret  string
	AppBaseURL  string
	CORSOrigins []string

	GoogleMapsKey string

	FirebaseJSON string
	FirebasePath string

	CentrifugoURL    string
	CentrifugoAPIKey string
	CentrifugoSecret string
	AblyKey          string

	PartnerKeys     []PartnerKey
	PartnerWebhooks map[string]WebhookConfig

	NvidiaKey       string
	NvidiaModel     string
	NvidiaBaseURL   string
	NvidiaExtraBody string

	S3Endpoint  string
	S3Region    string
	S3Bucket    string
	S3AccessKey string
	S3SecretKey string
	S3PublicURL string
	S3UseSSL    bool

	ONDC ONDC
}

func Load() (*Config, error) {
	_ = godotenv.Load()

	c := &Config{
		Env:              get("APP_ENV", get("NODE_ENV", "development")),
		Port:             get("PORT", "3000"),
		Role:             get("APP_ROLE", "all"),
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		DBPooled:         getBool("DB_POOLED", false),
		AutoMigrate:      getBool("AUTO_MIGRATE", true),
		RedisURL:         os.Getenv("REDIS_URL"),
		CronSecret:       os.Getenv("CRON_SECRET"),
		AppBaseURL:       strings.TrimRight(get("APP_BASE_URL", "http://localhost:3000"), "/"),
		GoogleMapsKey:    os.Getenv("GOOGLE_MAPS_API_KEY"),
		FirebaseJSON:     os.Getenv("FIREBASE_SERVICE_ACCOUNT_JSON"),
		FirebasePath:     get("FCM_SERVICE_ACCOUNT_PATH", "./service-account.json"),
		CentrifugoURL:    strings.TrimRight(os.Getenv("CENTRIFUGO_URL"), "/"),
		CentrifugoAPIKey: os.Getenv("CENTRIFUGO_API_KEY"),
		CentrifugoSecret: os.Getenv("CENTRIFUGO_TOKEN_SECRET"),
		AblyKey:          os.Getenv("ABLY_API_KEY"),
		NvidiaKey:        os.Getenv("NVIDIA_API_KEY"),
		NvidiaModel:      get("NVIDIA_NIM_MODEL", "nvidia/nemotron-3.5-bolt-e4b"),
		NvidiaBaseURL:    strings.TrimRight(get("NVIDIA_NIM_BASE_URL", "https://integrate.api.nvidia.com/v1"), "/"),
		NvidiaExtraBody:  os.Getenv("NVIDIA_NIM_EXTRA_BODY"),
		S3Endpoint:       os.Getenv("S3_ENDPOINT"),
		S3Region:         get("S3_REGION", "auto"),
		S3Bucket:         os.Getenv("S3_BUCKET"),
		S3AccessKey:      os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:      os.Getenv("S3_SECRET_KEY"),
		S3PublicURL:      strings.TrimRight(os.Getenv("S3_PUBLIC_URL"), "/"),
		S3UseSSL:         getBool("S3_USE_SSL", true),
	}

	for _, o := range strings.Split(os.Getenv("CORS_ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.CORSOrigins = append(c.CORSOrigins, o)
		}
	}

	c.PartnerKeys = parsePartnerKeys(os.Getenv("RIDE_API_KEYS"))

	if raw := os.Getenv("PARTNER_WEBHOOKS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.PartnerWebhooks); err != nil {
			return nil, fmt.Errorf("PARTNER_WEBHOOKS is not valid JSON: %w", err)
		}
	}

	c.ONDC = ONDC{
		Enabled:             getBool("ONDC_ENABLED", false),
		SubscriberID:        os.Getenv("ONDC_SUBSCRIBER_ID"),
		SubscriberURL:       strings.TrimRight(os.Getenv("ONDC_SUBSCRIBER_URL"), "/"),
		UniqueKeyID:         os.Getenv("ONDC_UNIQUE_KEY_ID"),
		SigningPrivateKey:   os.Getenv("ONDC_SIGNING_PRIVATE_KEY"),
		SigningPublicKey:    os.Getenv("ONDC_SIGNING_PUBLIC_KEY"),
		EncryptionPrivate:   os.Getenv("ONDC_ENCRYPTION_PRIVATE_KEY"),
		EncryptionPublic:    os.Getenv("ONDC_ENCRYPTION_PUBLIC_KEY"),
		ONDCPublicKey:       os.Getenv("ONDC_NETWORK_ENCRYPTION_PUBLIC_KEY"),
		RegistryURL:         strings.TrimRight(get("ONDC_REGISTRY_URL", "https://staging.registry.ondc.org"), "/"),
		Domain:              get("ONDC_DOMAIN", "ONDC:TRV10"),
		CityCode:            get("ONDC_CITY_CODE", "std:080"),
		CountryCode:         get("ONDC_COUNTRY_CODE", "IND"),
		CoreVersion:         get("ONDC_CORE_VERSION", "2.0.0"),
		SignatureTTLSeconds: getInt("ONDC_SIGNATURE_TTL_SECONDS", 300),
		SiteVerification:    os.Getenv("ONDC_SITE_VERIFICATION"),
	}

	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	switch c.Role {
	case "all", "api", "worker":
	default:
		return fmt.Errorf("APP_ROLE must be all, api or worker")
	}
	if c.CentrifugoURL != "" && (c.CentrifugoAPIKey == "" || c.CentrifugoSecret == "") {
		return fmt.Errorf("CENTRIFUGO_API_KEY and CENTRIFUGO_TOKEN_SECRET are required when CENTRIFUGO_URL is set")
	}
	if c.ONDC.Enabled {
		o := c.ONDC
		if o.SubscriberID == "" || o.UniqueKeyID == "" || o.SigningPrivateKey == "" || o.SigningPublicKey == "" {
			return fmt.Errorf("ONDC_SUBSCRIBER_ID, ONDC_UNIQUE_KEY_ID and the signing keys are required when ONDC_ENABLED=true")
		}
	}
	return nil
}

func (c *Config) IsProduction() bool { return c.Env == "production" }

func (c *Config) RunsAPI() bool    { return c.Role == "all" || c.Role == "api" }
func (c *Config) RunsWorker() bool { return c.Role == "all" || c.Role == "worker" }

func parsePartnerKeys(raw string) []PartnerKey {
	var keys []PartnerKey
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		i := strings.Index(entry, ":")
		if i < 0 {
			continue
		}
		slug, key := strings.TrimSpace(entry[:i]), strings.TrimSpace(entry[i+1:])
		if slug != "" && key != "" {
			keys = append(keys, PartnerKey{Slug: slug, Key: key})
		}
	}
	return keys
}

func get(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getBool(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

func getInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}
