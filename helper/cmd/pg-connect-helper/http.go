package main

import "go.datum.net/connect-go/masque"

// setHTTP applies the --http policy (auto, h3 or h2).
func setHTTP(c *masque.Config, v string) { c.HTTP = masque.HTTP(v) }
