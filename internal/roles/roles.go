// Package roles defines the ordered user roles.
package roles

// Role names as stored in users.role.
const (
	Member       = "member"
	Admin        = "admin"
	Configurator = "configurator"
)

var rank = map[string]int{Member: 1, Admin: 2, Configurator: 3}

// Has reports whether userRole is at least required. An unknown role on either
// side never passes.
func Has(userRole, required string) bool {
	need, ok := rank[required]
	return ok && rank[userRole] >= need
}
