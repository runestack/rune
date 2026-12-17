package types

// Warning is something about the server that its operator should act on.
// `rune status` and the dashboard show it as it is, to everyone who may read the
// server's health, but perhaps nothing else. So don't name services, secrets
// or where they are kept: give a number, and the command that lists them.
type Warning struct {
	Code    string // short and stable, for scripts: "disk-full"
	Error   bool   // something no longer works, rather than soon won't
	Message string // what is wrong, in one sentence without a period
	Action  string // what to do about it, the same way
}
