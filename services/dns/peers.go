package dns

// node is one node an answer names: who it is, where clients reach it, the sockets
// it holds for the name asked, and how loaded placement says it is.
type node struct {
	Peer      string
	Addresses []string
	Sockets   []socket
	Load      float64
}

// socket is what a node holds a listener for, a proxy's SRV id or the name it is
// resolved by, and the port.
type socket struct {
	Host string
	Port uint16
}
