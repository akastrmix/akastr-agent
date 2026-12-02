// Package xray holds what every reader of the 3x-ui Xray shares; its
// subpackages run, read and account for that Xray.
package xray

import "regexp"

// TestedVersion is the Xray release the Agent is tested with (docs/PROTOCOL.md,
// xui). Moving to another one starts on the test node; see Cloud UPDATE_GUIDE.
const TestedVersion = "26.7.28"

var ownedUser = regexp.MustCompile(`^ak-[a-z0-9]{1,61}$`)

// Owned reports whether an Xray user, the email of a 3x-ui client, is one
// Cloud owns.
func Owned(email string) bool { return ownedUser.MatchString(email) }
