package dream

// The database/sql drivers the database service's external engines connect with. A
// driver registers itself from its own init, so it is linked at the composition root
// and nowhere below it: the service and its engines stay driver-free.
import (
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)
