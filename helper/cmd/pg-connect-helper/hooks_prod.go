//go:build !testhooks

package main

import "pg-connect/helper/internal/netstack"

func installTestHooks(*netstack.Net) {}
