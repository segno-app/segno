// Package devkind is a device's kind, the icon every client shows for it (BP-CONN-07): the device reports it
// (Segno-Device kind=…, the latest report counts: a phone in Android Auto reports car); without a report it is other.
package devkind

import "strings"

// WebDevice starts the device id of each user's web page session (§7.9.14), WebDeviceOf: never listed in the live view
// or on the Devices page, never a player. A client may not sign in with an id that IsWeb (BP-AUTH-08).
const WebDevice = "admin-web"

// WebDeviceOf is the device id of user's web page session: one for all of the user's browsers (ADR-09).
func WebDeviceOf(user string) string { return WebDevice + "-" + user }

// IsWeb reports whether id is a web page session's device id (or the reserved bare prefix).
func IsWeb(id string) bool { return id == WebDevice || strings.HasPrefix(id, WebDevice+"-") }

// NotWebSQL is the SQL condition that the device id column col is not a web page session's.
func NotWebSQL(col string) string {
	return "(" + col + " != '" + WebDevice + "' AND substr(" + col + ", 1, 10) != '" + WebDevice + "-')"
}

// Kinds is the fixed set. An unknown reported value is stored as other, so new
// kinds can be added later without breaking old clients.
var Kinds = []string{"phone", "tablet", "laptop", "desktop", "car", "web", "other"}

// Norm maps a reported or chosen value to a kind: lower case, unknown → other, empty stays empty (none).
func Norm(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return ""
	}
	for _, k := range Kinds {
		if v == k {
			return k
		}
	}
	return "other"
}

// Effective is the kind clients get: the reported one, else other.
func Effective(reported string) string {
	if k := Norm(reported); k != "" {
		return k
	}
	return "other"
}

// Client is a device's line for the log: "app/version kind", e.g. "segno-macos/2.4.0 laptop"; parts that are empty
// are left out ("segno-macos laptop", "laptop", "").
func Client(app, version, kind string) string {
	c := app
	if version != "" {
		c += "/" + version
	}
	return strings.TrimSpace(c + " " + kind)
}
