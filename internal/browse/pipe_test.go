package browse

import (
	"bufio"
	"net"
)

func netPipe() (net.Conn, net.Conn) { return net.Pipe() }

func bufioReader(c net.Conn) *bufio.Reader { return bufio.NewReader(c) }
