// Package clientclock is a processor that corrects the clock of the client
// that sent a request. A browser or a phone keeps its own time, which can be
// minutes or days from the collector's; the client states it on every export
// in the x-client-time header, and the processor shifts every span and log
// record of that request by the difference, so the data lands where it
// happened by the collector's clock. The shift is recorded on each item as
// clock.offset_ms, and every request is counted by what was done with it.
//
// The header reaches the processor as client metadata, so the receiver in
// front of it must set include_metadata; without it every request counts as
// carrying no header.
//
//go:generate go tool mdatagen metadata.yaml
package clientclock
