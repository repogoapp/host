package main

import (
	"fmt"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/randhex"
)

// localConf is written 0600; reading it is the entire local authentication story.
type localConf struct {
	Port     int    `json:"port"`
	Token    string `json:"token"`
	ServerID string `json:"server_id"`
	// LAN and NoTailscale are the lan and tailscale options (hostoptions) until
	// the user sets one, and a copy after: releases up to 0.1.60 read only
	// these, and an update can roll back to one.
	LAN         bool `json:"lan,omitempty"`
	NoTailscale bool `json:"no_tailscale,omitempty"`
}

func confPath() (string, error) {
	path, err := apphome.Path("runtime.json")
	if err != nil {
		return "", fmt.Errorf("locate state dir: %w", err)
	}
	return path, nil
}

func loadOrCreateConf(path string) (*localConf, error) {
	var c localConf
	found, err := apphome.ReadJSON(path, &c)
	switch {
	case !found && err != nil:
		return nil, err
	case err == nil && c.Token != "" && c.ServerID != "":
		return &c, nil
	}
	// A corrupt file is regenerated: clients re-read it, refusing to start is worse.

	c = localConf{Token: randhex.New(32), ServerID: ids.New()}
	if err := writeConf(path, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// saveDirect records which direct paths the host serves; nil leaves one as it is.
func saveDirect(lan, tailscale *bool) error {
	path, err := confPath()
	if err != nil {
		return err
	}
	c, err := loadOrCreateConf(path)
	if err != nil {
		return err
	}
	was := *c
	if lan != nil {
		c.LAN = *lan
	}
	if tailscale != nil {
		c.NoTailscale = !*tailscale
	}
	if *c == was {
		return nil
	}
	return writeConf(path, c)
}

func writeConf(path string, c *localConf) error {
	return apphome.WriteJSON(path, c, 0o600)
}
