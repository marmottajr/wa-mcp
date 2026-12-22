package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"wa-mcp/internal/config"
	"wa-mcp/internal/ownphoto"
)

// runProfilePhoto: own profile photo, through the running service (this process never connects to WhatsApp).
// Prints the result as JSON; a non-nil error means a nonzero exit code.
func runProfilePhoto(ctx context.Context, cfg *config.Config, out io.Writer, args []string) error {
	c := ownphoto.CLI{ControlDir: controlDir(cfg), UploadsDir: cfg.Paths.UploadsDir}
	var res ownphoto.Result
	switch {
	case len(args) == 2 && args[0] == "set":
		if err := c.CheckFile(args[1]); err != nil {
			return err
		}
		res = c.Set(ctx, args[1])
	case len(args) == 1 && args[0] == "get":
		res = c.Get(ctx)
	default:
		return errors.New("usage: wa-mcp profile-photo set <file in the uploads directory> | get")
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false) // keep & in the URL
	if err := enc.Encode(res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("profile-photo %s: %s", args[0], res.Error)
	}
	return nil
}
