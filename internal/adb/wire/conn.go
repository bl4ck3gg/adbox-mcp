package wire

import (
	"net"

	"adbox-mcp/internal/adb/internal/errors"
)

const (
	// 协议格式为 4 位十六进制长度+内容，最大 0xFFFF。
	MaxMessageLength = 65535
)

/*
Conn is a normal connection to an adb server.

For most cases, usage looks something like:

	conn := wire.Dial()
	conn.SendMessage(data)
	conn.ReadStatus() == StatusSuccess || StatusFailure
	conn.ReadMessage()
	conn.Close()

For some messages, the server will return more than one message (but still a single
status). Generally, after calling ReadStatus once, you should call ReadMessage until
it returns an io.EOF error. Note: the protocol docs seem to suggest that connections will be
kept open for multiple commands, but this is not the case. The official client closes
a connection immediately after its read the response, in most cases. The docs might be
referring to the connection between the adb server and the device, but I haven't confirmed
that.

For most commands, the server will close the connection after sending the response.
You should still always call Close() when you're done with the connection.
*/
type Conn struct {
	Scanner
	Sender
	// RawTCPConn 为建立连接时的 *net.TCPConn，供 CloseWrite 半关闭写端（如对端需 stdin EOF）；非 TCP 或未设置时为 nil。
	RawTCPConn *net.TCPConn
	// Raw 是建立连接时的 net.Conn 本身（可能是 SOCKS5 包装，不一定是 *net.TCPConn）。
	// 它只用于设置读写 deadline：设备 socket 被切到原始字节流之后，卡住的一次读
	// 只能靠 deadline 收回来，否则整个 Start 会挂死。
	Raw net.Conn
}

func NewConn(scanner Scanner, sender Sender) *Conn {
	return &Conn{Scanner: scanner, Sender: sender, RawTCPConn: nil}
}

// NewSyncConn returns connection that can operate in sync mode.
// The connection must already have been switched (by sending the sync command
// to a specific device), or the return connection will return an error.
func (c *Conn) NewSyncConn() *SyncConn {
	return &SyncConn{
		SyncScanner: c.Scanner.NewSyncScanner(),
		SyncSender:  c.Sender.NewSyncSender(),
	}
}

// RoundTripSingleResponse sends a message to the server, and reads a single
// message response. If the reponse has a failure status code, returns it as an error.
func (conn *Conn) RoundTripSingleResponse(req []byte) (resp []byte, err error) {
	if err = conn.SendMessage(req); err != nil {
		return nil, err
	}

	_, err = conn.ReadStatus(string(req))
	if err != nil {
		return nil, err
	}

	return conn.ReadMessage()
}

// RoundTripSingleResponse sends a message to the server
// Only read status
func (conn *Conn) RoundTripSingleNoResponse(req []byte) (err error) {
	err = conn.SendMessage(req)
	if err != nil {
		return
	}
	_, err = conn.ReadStatus(string(req))
	return
}

func (conn *Conn) Close() error {
	errs := struct {
		SenderErr  error
		ScannerErr error
	}{
		SenderErr:  conn.Sender.Close(),
		ScannerErr: conn.Scanner.Close(),
	}

	if errs.ScannerErr != nil || errs.SenderErr != nil {
		return &errors.Err{
			Code:    errors.NetworkError,
			Message: "error closing connection",
			Details: errs,
		}
	}
	return nil
}

// CloseWrite 半关闭 TCP 写端，使对端 shell 收到 stdin EOF（须 RawTCPConn 非 nil）。
func (conn *Conn) CloseWrite() error {
	if conn == nil || conn.RawTCPConn == nil {
		return nil
	}
	return conn.RawTCPConn.CloseWrite()
}
