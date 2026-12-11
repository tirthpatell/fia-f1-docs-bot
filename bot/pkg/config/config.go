package config

import (
	"fmt"

	"github.com/spf13/viper"
)

// Config represents the configuration of the bot.
type Config struct {
	// Storage configuration
	DBHost     string `mapstructure:"DB_HOST"`
	DBPort     string `mapstructure:"DB_PORT"`
	DBUser     string `mapstructure:"DB_USER"`
	DBPassword string `mapstructure:"DB_PASSWORD"`
	DBName     string `mapstructure:"DB_NAME"`
	DBSSLMode  string `mapstructure:"DB_SSL_MODE"`

	// Other configuration
	FIAUrl              string `mapstructure:"FIA_URL"`
	ThreadsAccessToken  string `mapstructure:"THREADS_ACCESS_TOKEN"`
	ThreadsUserID       string `mapstructure:"THREADS_USER_ID"`
	ThreadsClientID     string `mapstructure:"THREADS_CLIENT_ID"`
	ThreadsClientSecret string `mapstructure:"THREADS_CLIENT_SECRET"`
	ThreadsRedirectURI  string `mapstructure:"THREADS_REDIRECT_URI"`
	// ScrapeInterval is how often (seconds) the full documents page is read.
	ScrapeInterval int `mapstructure:"SCRAPE_INTERVAL"`
	// ScrapeIntervalActive is how often (seconds) the bot checks for new
	// documents while an event is producing them; the extra checks use the
	// small per-event endpoint. 0 turns the faster checks off.
	ScrapeIntervalActive int    `mapstructure:"SCRAPE_INTERVAL_ACTIVE"`
	DocumentsToFetch     int    `mapstructure:"DOCUMENTS_TO_FETCH"`
	GeminiAPIKey         string `mapstructure:"GEMINI_API_KEY"`
	GeminiModels         string `mapstructure:"GEMINI_MODELS"`
	PicsurAPI            string `mapstructure:"PICSUR_API"`
	PicsurURL            string `mapstructure:"PICSUR_URL"`
	PicsurUploadURL      string `mapstructure:"PICSUR_UPLOAD_URL"`
	ShortenerAPIKey      string `mapstructure:"SHORTENER_API_KEY"`
	ShortenerURL         string `mapstructure:"SHORTENER_URL"`

	// Logging configuration
	LogLevel     string `mapstructure:"LOG_LEVEL"`
	LogAddSource bool   `mapstructure:"LOG_ADD_SOURCE"`
	Environment  string `mapstructure:"ENVIRONMENT"`
	Version      string `mapstructure:"VERSION"`
}

// Load loads the configuration from environment variables and .env file.
func Load() (*Config, error) {
	viper.SetConfigFile(".env")
	viper.AddConfigPath(".")
	viper.AutomaticEnv()

	if err := viper.ReadInConfig(); err != nil {
		fmt.Printf("Error reading config file: %s\n", err)
	}

	// Set default values before unmarshalling so they take effect
	viper.SetDefault("SCRAPE_INTERVAL", 30)
	// fia.com's robots.txt asks for 10 seconds between requests
	viper.SetDefault("SCRAPE_INTERVAL_ACTIVE", 10)
	viper.SetDefault("DOCUMENTS_TO_FETCH", 15)
	// Comma-separated Gemini models in order of preference. An optional
	// suffix sets the thinking level (:minimal, :low, :medium, :high); less
	// thinking is faster.
	viper.SetDefault("GEMINI_MODELS", "gemini-3.1-flash-lite:minimal,gemini-2.5-flash-lite")
	// Optional; needs a default so viper reads it from the environment
	viper.SetDefault("PICSUR_UPLOAD_URL", "")
	viper.SetDefault("DB_PORT", "5432")
	viper.SetDefault("DB_SSL_MODE", "disable")
	viper.SetDefault("LOG_LEVEL", "info")
	viper.SetDefault("LOG_ADD_SOURCE", false)
	viper.SetDefault("ENVIRONMENT", "production")
	viper.SetDefault("VERSION", "unknown")

	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// Validate required fields
	if cfg.ThreadsAccessToken == "" {
		return nil, fmt.Errorf("THREADS_ACCESS_TOKEN is required")
	}
	if cfg.ThreadsUserID == "" {
		return nil, fmt.Errorf("THREADS_USER_ID is required")
	}
	if cfg.ThreadsClientID == "" {
		return nil, fmt.Errorf("THREADS_CLIENT_ID is required")
	}
	if cfg.ThreadsClientSecret == "" {
		return nil, fmt.Errorf("THREADS_CLIENT_SECRET is required")
	}
	if cfg.ThreadsRedirectURI == "" {
		return nil, fmt.Errorf("THREADS_REDIRECT_URI is required")
	}
	if cfg.PicsurAPI == "" {
		return nil, fmt.Errorf("PICSUR_API is required")
	}
	if cfg.GeminiAPIKey == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY is required")
	}
	if cfg.GeminiModels == "" {
		return nil, fmt.Errorf("GEMINI_MODELS is required")
	}
	if cfg.PicsurURL == "" {
		return nil, fmt.Errorf("PICSUR_URL is required")
	}
	if cfg.ShortenerAPIKey == "" {
		return nil, fmt.Errorf("SHORTENER_API_KEY is required")
	}
	if cfg.ShortenerURL == "" {
		return nil, fmt.Errorf("SHORTENER_URL is required")
	}

	if cfg.DocumentsToFetch <= 0 {
		return nil, fmt.Errorf("DOCUMENTS_TO_FETCH must be positive, got %d", cfg.DocumentsToFetch)
	}
	if cfg.ScrapeInterval <= 0 {
		return nil, fmt.Errorf("SCRAPE_INTERVAL must be positive, got %d", cfg.ScrapeInterval)
	}
	if cfg.ScrapeIntervalActive < 0 {
		return nil, fmt.Errorf("SCRAPE_INTERVAL_ACTIVE must not be negative, got %d", cfg.ScrapeIntervalActive)
	}

	// Validate PostgreSQL configuration
	if cfg.DBHost == "" {
		return nil, fmt.Errorf("DB_HOST is required")
	}
	if cfg.DBUser == "" {
		return nil, fmt.Errorf("DB_USER is required")
	}
	if cfg.DBPassword == "" {
		return nil, fmt.Errorf("DB_PASSWORD is required")
	}
	if cfg.DBName == "" {
		return nil, fmt.Errorf("DB_NAME is required")
	}

	return &cfg, nil
}
