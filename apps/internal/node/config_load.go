package node

import (
	"encoding/json"
	"errors"
	"io"
	"os"
)

// LoadConfig reads and decodes one runner configuration file with the Runner
// entry's rules: strict decoding and a single JSON document. It is the shared
// loader for the entry itself and for bootstrap configuration preparation, so
// both accept exactly the same documents. Validation (Config.Validate)
// stays separate: it has runtime side effects (the runtime directory) and is
// applied by the caller.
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
		return Config{}, errors.New("unexpected runner configuration content")
	}
	return cfg, nil
}
