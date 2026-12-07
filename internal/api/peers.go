package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/NetSepio/erebrus/internal/store"
	"github.com/gin-gonic/gin"
)

// ErrInvalidPeer marks an upsert refused because of the request itself: a
// field fails validation, or a sealed PSK does not open or does not match this
// peer and node. Only these get 400. The gateway reads a 400 on a sealed
// upsert as a refused PSK (PQ_UNAVAILABLE), so failures on the node, such as
// a WireGuard sync or store error, must not be reported as 400.
var ErrInvalidPeer = errors.New("invalid peer request")

// ErrPeerPending means the stored peer has yet to be applied to WireGuard.
var ErrPeerPending = errors.New("peer configuration pending")

func (s *Server) handlePutPeer(c *gin.Context) {
	id := c.Param("id")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var req PeerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return
	}
	if req.Name == "" || req.WGPublicKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name and wg_public_key are required"})
		return
	}
	if s.currentStatus() == "draining" {
		c.JSON(http.StatusConflict, gin.H{"error": "node is draining"})
		return
	}
	bundle, err := s.prov.UpsertPeer(c.Request.Context(), id, req)
	if err != nil {
		// Detail is logged, never returned, to avoid leaking internals.
		switch {
		case errors.Is(err, store.ErrSubnetExhausted):
			c.JSON(http.StatusConflict, gin.H{"error": "address pool exhausted"})
		case errors.Is(err, ErrInvalidPeer):
			slog.Warn("provision peer refused", "peer", id, "err", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "could not provision peer"})
		default:
			slog.Error("provision peer failed", "peer", id, "err", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		}
		return
	}
	c.JSON(http.StatusOK, bundle)
}

func (s *Server) handleDeletePeer(c *gin.Context) {
	if err := s.prov.DeletePeer(c.Request.Context(), c.Param("id")); err != nil {
		slog.Error("delete peer failed", "peer", c.Param("id"), "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) handleCredentials(c *gin.Context) {
	bundle, err := s.prov.Credentials(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "unknown peer"})
			return
		}
		if errors.Is(err, ErrPeerPending) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ErrPeerPending.Error()})
			return
		}
		slog.Error("fetch credentials failed", "peer", c.Param("id"), "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, bundle)
}

func (s *Server) handleListPeers(c *gin.Context) {
	peers, err := s.prov.ListPeers(c.Request.Context())
	if err != nil {
		slog.Error("list peers failed", "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}
	c.JSON(http.StatusOK, peers)
}
