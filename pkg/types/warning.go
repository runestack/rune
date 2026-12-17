package types

// Warning is something about the server that its operator should act on.
// `rune status` and the dashboard show it as it is, to everyone who may read
// health: no secrets, and no paths that help to find them.
type Warning struct {
	Code    string // short and stable, for scripts: "disk-full"
	Error   bool   // something no longer works, rather than soon won't
	Message string // what is wrong, in one sentence without a period
	Action  string // what to do about it, the same way
}
