package intake

// Shared intake.json loading and structural validation. LoadConfig is the
// single decoder for the entry and bootstrap configuration preparation, so
// both accept exactly the same documents; ValidateConfig applies the entry's
// admission checks (including the model-command startup admission) without
// starting anything or mutating the document.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// ValidateConfig applies the Intake entry's structural admission checks to a
// decoded configuration. It performs no I/O and never mutates cfg.
func ValidateConfig(cfg Config) error {
	if !dialog.ValidURL(cfg.Server) || len(cfg.Model) == 0 || cfg.Model[0] == "" || cfg.ModelTimeout < 0 {
		return errors.New("invalid intake configuration: check server, model and model_timeout")
	}
	if err := ValidateModelCommand(cfg.Model); err != nil {
		return errors.New("invalid intake configuration: " + err.Error())
	}
	if cfg.DataDir != "" && !filepath.IsAbs(cfg.DataDir) {
		return errors.New("invalid intake configuration: data_dir must be absolute")
	}
	for i, a := range cfg.Transcribe {
		if a == "" || i == 0 && strings.ContainsAny(a, "\x00") {
			return errors.New("invalid intake configuration: transcribe must be a non-empty command")
		}
	}
	return nil
}

// LoadConfig reads and decodes one intake configuration file with the entry's
// rules: strict decoding, a single JSON document, and ValidateConfig. The
// listen-address default stays with the caller: it is a start-time decision.
func LoadConfig(file string) (Config, error) {
	var cfg Config
	f, err := os.Open(file)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&cfg); err != nil {
		return Config{}, err
	}
	if d.Decode(new(any)) != io.EOF {
		return Config{}, fmt.Errorf("unexpected intake configuration content")
	}
	if err := ValidateConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
