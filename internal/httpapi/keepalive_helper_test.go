package httpapi

import (
	"context"
	"net/http/httptrace"
)

// httptraceConn records the local address of the connection each request uses.
func httptraceConn(ctx context.Context, out *[]string) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		*out = append(*out, i.Conn.LocalAddr().String())
	}})
}
