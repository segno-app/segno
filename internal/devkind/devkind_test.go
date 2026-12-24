package devkind

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// The kind is the device's own report (§7.9.17); without one it is other, whatever the platform.
func TestKind(t *testing.T) {
	for _, c := range []struct{ reported, want string }{
		{"", "other"},
		{"laptop", "laptop"},
		{"tablet", "tablet"},
		{"Car", "car"},
		{"toaster", "other"},
	} {
		if got := Effective(c.reported); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

// A web session id is admin-web or admin-web-<user>; NotWebSQL agrees with IsWeb (BP-AUTH-08).
func TestWebIDs(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for id, web := range map[string]bool{"admin-web": true, WebDeviceOf("u_1"): true, "admin-web2": false, "admin-we": false,
		"phone": false, "": false} {
		if IsWeb(id) != web {
			t.Errorf("IsWeb(%q) = %v", id, !web)
		}
		var notWeb bool
		if err := db.QueryRow("SELECT "+NotWebSQL("?1"), id).Scan(&notWeb); err != nil {
			t.Fatal(err)
		}
		if notWeb == web {
			t.Errorf("NotWebSQL(%q) = %v", id, notWeb)
		}
	}
}
