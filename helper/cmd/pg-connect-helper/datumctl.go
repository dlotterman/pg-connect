package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// datumCLI runs datumctl with the caller's environment (login, network
// settings); it adds nothing but --project.
type datumCLI struct{ bin, project, ns string }

func (d *datumCLI) cmd(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	args = append(args, "--project", d.project)
	c := exec.CommandContext(ctx, d.bin, args...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 400 {
			msg = msg[:400] + "..."
		}
		return nil, &cliError{args: strings.Join(args[:min(len(args), 3)], " "), msg: msg, err: err}
	}
	return out.Bytes(), nil
}

type cliError struct {
	args, msg string
	err       error
}

func (e *cliError) Error() string { return fmt.Sprintf("datumctl %s: %v: %s", e.args, e.err, e.msg) }

func (d *datumCLI) get(ctx context.Context, res, name string) ([]byte, bool, error) {
	b, err := d.cmd(ctx, nil, "get", res, name, "-n", d.ns, "-o", "json")
	var ce *cliError
	if errors.As(err, &ce) && (strings.Contains(ce.msg, "NotFound") || strings.Contains(ce.msg, "not found")) {
		return nil, false, nil
	}
	return b, err == nil, err
}

func (d *datumCLI) list(ctx context.Context, res string) ([]byte, error) {
	return d.cmd(ctx, nil, "get", res, "-n", d.ns, "-o", "json")
}

func (d *datumCLI) apply(ctx context.Context, manifest []byte) error {
	_, err := d.cmd(ctx, manifest, "apply", "-f", "-")
	return err
}

func (d *datumCLI) delete(ctx context.Context, res, name string) error {
	_, err := d.cmd(ctx, nil, "delete", res, name, "-n", d.ns, "--wait=false")
	return err
}
