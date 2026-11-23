#[allow(warnings)]
mod bindings;

use bindings::{Connection, Guest, Verdict};

// A REAL PROXY AUTHORIZER, and the only one in the tree.
//
// It drives both arms, chosen by what it was asked, so a test can reach each:
//
//   server-name "denied.example.com"  -> refuse, naming the source and the host
//   protocol "mute"                   -> refuse with no reason, still a refusal
//   anything else                     -> allow
//
// THE REFUSAL ECHOES WHAT IT WAS GIVEN, because an authorizer that ignored its
// argument and refused a constant would satisfy every assertion about the arm.
struct Component;

impl Guest for Component {
    fn authorize(conn: Connection) -> Verdict {
        if conn.server_name == "denied.example.com" {
            return Verdict::Refuse(format!(
                "{} may not reach {} over {}/{}",
                conn.source, conn.host, conn.protocol, conn.transport
            ));
        }
        if conn.protocol == "mute" {
            return Verdict::Refuse(String::new());
        }
        Verdict::Allow
    }
}

bindings::export!(Component with_types_in bindings);
