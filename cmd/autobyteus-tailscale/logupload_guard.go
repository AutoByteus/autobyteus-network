//go:build !ts_omit_logtail

package main

// logUploadBuilt is true: this build was made without -tags ts_omit_logtail and could upload the network library's
// logs to Tailscale. Such a build refuses to start (README "Privacy": nothing from these machines goes to Tailscale's
// log service).
const logUploadBuilt = true
