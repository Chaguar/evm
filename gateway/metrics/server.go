/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package metrics

import (
	"crypto/tls"
	"errors"
	"net/http"

	"github.com/Chaguar/committer/utils/connection"
	"github.com/hyperledger/fabric-x-evm/common"
)

// Server serves Default() at /metrics, over HTTPS when TLS is configured.
type Server struct {
	*http.Server
}

// NewServer builds a metrics server for addr. Certificates are read here, so
// relative paths resolve against the current working directory.
func NewServer(addr string, tlsCfg common.TLSConfig) (*Server, error) {
	tlsConf, err := serverTLS(tlsCfg)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", Default().Handler())
	return &Server{&http.Server{Addr: addr, Handler: mux, TLSConfig: tlsConf}}, nil
}

// Scheme is "https" when TLS is configured, else "http".
func (s *Server) Scheme() string {
	if s.TLSConfig != nil {
		return "https"
	}
	return "http"
}

// Serve listens and serves until Shutdown or Close; those return nil.
func (s *Server) Serve() error {
	var err error
	if s.TLSConfig != nil {
		err = s.ListenAndServeTLS("", "") // certs come from TLSConfig
	} else {
		err = s.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// serverTLS returns nil (plain HTTP) for an empty or "none" mode, like the committer.
func serverTLS(cfg common.TLSConfig) (*tls.Config, error) {
	creds, err := connection.NewServerTLSCredentials(connection.TLSConfig{
		Mode:        cfg.Mode,
		CertPath:    cfg.CertPath,
		KeyPath:     cfg.KeyPath,
		CACertPaths: cfg.CACertPaths,
	})
	if err != nil {
		return nil, err
	}
	return creds.CreateServerTLSConfig()
}
