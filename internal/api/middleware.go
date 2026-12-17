package api

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/NetSepio/erebrus/internal/gatewayauth"
	"github.com/gin-gonic/gin"
)

var warnOnce sync.Once

// Only peer routes support the legacy debug credentials.
func (s *Server) peerAuth(purpose string) gin.HandlerFunc {
	return s.gatewayAuth(purpose, s.cfg.RunType == "debug")
}

func (s *Server) gatewayAuthForPurpose(purpose string) gin.HandlerFunc {
	return s.gatewayAuth(purpose, false)
}

// gatewayAuth reads the node's credentials on every request: registration can
// complete after the API starts serving (ND-02), and the gateway key can be
// pinned or rotated (ND-07).
func (s *Server) gatewayAuth(purpose string, legacyDebug bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		nodeID, nodeKey, gwKeys := s.cfg.NodeAuth()
		if nodeKey == "" {
			if legacyDebug {
				warnOnce.Do(func() {
					slog.Warn("NODE_KEY not set — peer API is UNAUTHENTICATED (debug only)")
				})
				c.Next()
				return
			}
			warnOnce.Do(func() {
				slog.Error("NODE_KEY not set in release mode — peer API is DISABLED until configured")
			})
			c.AbortWithStatusJSON(http.StatusServiceUnavailable,
				gin.H{"error": "node API disabled: NODE_KEY not configured"})
			return
		}

		bearer := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
		headerKey := strings.TrimSpace(c.GetHeader("X-Erebrus-Node-Key"))

		if len(gwKeys) > 0 && bearer != "" && headerKey != "" {
			_, err := gatewayauth.VerifyGatewayCallPurposeAny(bearer, gwKeys, nodeID, purpose)
			if err == nil && subtle.ConstantTimeCompare([]byte(headerKey), []byte(nodeKey)) == 1 {
				c.Next()
				return
			}
		}

		// Debug fallback: legacy single bearer (NODE_API_TOKEN style).
		if legacyDebug && bearer != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(nodeKey)) == 1 {
			c.Next()
			return
		}

		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	}
}
