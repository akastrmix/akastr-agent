// Package xray holds what every reader of the Agent's own Xray shares; its
// subpackages read its access log and account for its connections.
package xray

import "regexp"

var ownedUser = regexp.MustCompile(`^ak-[a-z0-9]{1,61}$`)

// Owned reports whether an Xray user is an account of Cloud's: the login of a
// mixed inbound is a user as well.
func Owned(email string) bool { return ownedUser.MatchString(email) }
