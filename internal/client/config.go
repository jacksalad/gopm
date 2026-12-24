package client

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"gopm/internal/common"
)

// FileConfig is the JSON layout of the -config file.
type FileConfig struct {
	Server   string     `json:"server"`
	Token    string     `json:"token,omitempty"`
	Retry    bool       `json:"retry,omitempty"`
	Mappings []MapEntry `json:"mappings"`
}

// MapEntry is one port mapping in a config file.
type MapEntry struct {
	Name  string `json:"name,omitempty"`
	Local string `json:"local"` // local address or port, same syntax as -local
	Map   int    `json:"map"`   // server exposed port
}

// LoadConfig reads and validates a client config file.
func LoadConfig(path string) (*FileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg FileConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	cfg.Server = strings.TrimSpace(cfg.Server)
	if cfg.Server == "" {
		return nil, fmt.Errorf("%s: server is required", path)
	}
	if len(cfg.Mappings) == 0 {
		return nil, fmt.Errorf("%s: at least one mapping is required", path)
	}
	seen := make(map[int]bool)
	for i := range cfg.Mappings {
		e := &cfg.Mappings[i]
		e.Local = strings.TrimSpace(e.Local)
		switch {
		case e.Local == "":
			return nil, fmt.Errorf("%s: mappings[%d].local is required", path, i)
		case e.Map <= 0 || e.Map > 65535:
			return nil, fmt.Errorf("%s: mappings[%d].map %d is not a valid port", path, i, e.Map)
		case seen[e.Map]:
			return nil, fmt.Errorf("%s: map port %d is listed more than once", path, e.Map)
		}
		seen[e.Map] = true
	}
	return &cfg, nil
}

// Multi runs several mappings from one process. Each mapping is an
// independent Client with its own control connection (the protocol ties a
// control connection to exactly one mapping), sharing server, token and
// retry settings.
type Multi struct {
	clients  []*Client
	errCh    chan error
	done     chan struct{}
	stopOnce sync.Once
}

// NewMulti creates a Multi for the given config.
func NewMulti(cfg *FileConfig) *Multi {
	m := &Multi{
		errCh: make(chan error, len(cfg.Mappings)),
		done:  make(chan struct{}),
	}
	for _, e := range cfg.Mappings {
		m.clients = append(m.clients, NewClient(ClientConfig{
			ServerAddr: cfg.Server,
			LocalAddr:  common.NormalizeLocalAddr(e.Local),
			MapPort:    e.Map,
			Token:      cfg.Token,
			Name:       e.Name,
			Retry:      cfg.Retry,
		}))
	}
	return m
}

// Run starts every mapping and blocks until all of them have ended. A
// mapping that fails permanently (e.g. its port is taken by another client)
// is reported and given up on while the others keep running. Run returns
// the first such error once nothing is left to do, or nil if the process
// was stopped.
func (m *Multi) Run() error {
	var wg sync.WaitGroup
	for _, c := range m.clients {
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			if err := c.Run(); err != nil {
				common.Error("mapping %d stopped: %v", c.cfg.MapPort, err)
				m.errCh <- err
			}
		}(c)
	}
	wg.Wait()

	select {
	case <-m.done:
		return nil // stopped on purpose; per-mapping errors were already logged
	default:
	}
	select {
	case err := <-m.errCh:
		return err
	default:
		return nil
	}
}

// Stop signals every mapping to stop.
func (m *Multi) Stop() {
	m.stopOnce.Do(func() {
		close(m.done)
		for _, c := range m.clients {
			c.Stop()
		}
	})
}
