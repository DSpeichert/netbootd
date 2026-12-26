package tftpd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/serve"
	"github.com/DSpeichert/netbootd/store"
	"github.com/pin/tftp"
)

func (server *Server) tftpReadHandler(filename string, rf io.ReaderFrom) error {
	raddr := rf.(tftp.OutgoingTransfer).RemoteAddr() // net.UDPAddr
	laddr := rf.(tftp.RequestPacketInfo).LocalIP()

	server.logger.Info().
		Str("path", filename).
		Str("client", raddr.IP.String()).
		Msg("new TFTP request")

	manifest := store.Effective(server.store, server.store.FindByIP(raddr.IP))
	if manifest == nil {
		server.logger.Info().
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Msg("no manifest for client")
		server.Metrics.Transfer("tftp", "", false, 0)
		return errors.New("no manifest for client: " + raddr.IP.String())
	}

	file, err := serve.Resolve(manifest, server.rootPath, serve.Request{
		Path:     filename,
		LocalIP:  laddr,
		RemoteIP: raddr.IP,
		HttpBaseUrl: &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.HttpPort)),
		},
		ApiBaseUrl: &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.ApiPort)),
		},
		SyslogHost: net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.SyslogPort)),
	})
	if err != nil {
		server.logger.Error().
			Err(err).
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Msg("cannot serve request")
		server.record(manifest.ID, filename, "", 0, err)
		return clientError(err)
	}

	server.logger.Trace().
		Interface("mount", file.Mount).
		Str("kind", string(file.Kind)).
		Msg("resolved request")

	var body io.Reader
	if file.Kind == serve.KindProxy {
		resp, err := server.fetch(file.ProxyURL.String(), filename, raddr)
		if err != nil {
			server.logger.Error().
				Err(err).
				Str("url", file.ProxyURL.String()).
				Str("path", filename).
				Str("client", raddr.IP.String()).
				Msg("upstream request failed")
			server.record(manifest.ID, filename, file.Kind, 0, err)
			return clientError(err)
		}
		defer resp.Body.Close()
		// Use ContentLength, if provided, to set the tsize option
		if resp.ContentLength >= 0 {
			rf.(tftp.OutgoingTransfer).SetSize(resp.ContentLength)
		}
		body = resp.Body
	} else {
		defer file.Body.Close()
		rf.(tftp.OutgoingTransfer).SetSize(file.Size)
		body = file.Body
	}

	n, err := rf.ReadFrom(body)
	if err != nil {
		server.logger.Error().
			Err(err).
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Int64("sent", n).
			Msg("transfer failed")
		server.record(manifest.ID, filename, file.Kind, n, err)
		return err
	}

	server.logger.Info().
		Str("path", filename).
		Str("client", raddr.IP.String()).
		Str("kind", string(file.Kind)).
		Int64("sent", n).
		Msg("transfer finished")
	server.record(manifest.ID, filename, file.Kind, n, nil)
	return nil
}

// clientError is what a TFTP client is told: the error details (host paths,
// template errors) stay in the log.
func clientError(err error) error {
	switch {
	case errors.Is(err, serve.ErrNotFound):
		return errors.New("file not found")
	case errors.Is(err, serve.ErrForbidden):
		return errors.New("access violation")
	default:
		return errors.New("server error")
	}
}

func (server *Server) record(manifestID, filename string, kind serve.Kind, sent int64, err error) {
	server.Metrics.Transfer("tftp", string(kind), err == nil, sent)
	fields := map[string]string{"path": filename, "sent": strconv.FormatInt(sent, 10)}
	if kind != "" {
		fields["kind"] = string(kind)
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	server.Events.Add(events.Event{Manifest: manifestID, Type: events.TypeTFTP, Message: filename, Fields: fields})
}

// fetch GETs a proxy mount's upstream URL on behalf of a TFTP client.
func (server *Server) fetch(proxyURL, filename string, raddr net.UDPAddr) (*http.Response, error) {
	req, err := http.NewRequest("GET", proxyURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Add("X-Forwarded-For", raddr.IP.String())
	req.Header.Add("X-TFTP-Port", fmt.Sprintf("%d", raddr.Port))
	req.Header.Add("X-TFTP-File", filename)
	resp, err := server.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: upstream returned %s", serve.ErrNotFound, resp.Status)
		}
		return nil, fmt.Errorf("HTTP request error: %s", resp.Status)
	}
	return resp, nil
}
