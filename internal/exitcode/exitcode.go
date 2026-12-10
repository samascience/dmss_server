// Package exitcode defines the exit statuses the bridge uses to tell its
// supervisor whether starting it again could help. The values follow
// sysexits.h so they stay clear of the shell and signal ranges.
package exitcode

const (
	// Failure is any unclassified error.
	Failure = 1
	// NotFound means the cloud has no online recorder for the serial number.
	// The recorder may simply be offline, so a later retry can succeed.
	NotFound = 69
	// Retry means the bridge could not start because of cloud or network
	// trouble that a later retry can fix.
	Retry = 75
	// Auth means a credential was rejected. Retrying cannot help and repeated
	// logins could lock the recorder account.
	Auth = 77
	// Config means the private configuration or the arguments are invalid.
	Config = 78
)
