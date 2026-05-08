package auth

import (
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// CustomClaims are the JWT claims for Docker registry auth tokens.
type CustomClaims struct {
	jwt.RegisteredClaims
	// Access lists the granted scopes.
	Access []TokenScope `json:"access"`
}

// TokenScope represents a single granted scope entry in the JWT.
type TokenScope struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// TokenService handles JWT token generation and validation.
type TokenService struct {
	secret      []byte
	serviceName string
	expiry      time.Duration
}

// NewTokenService creates a new TokenService.
func NewTokenService(secret string, serviceName string, expiry time.Duration) *TokenService {
	return &TokenService{
		secret:      []byte(secret),
		serviceName: serviceName,
		expiry:      expiry,
	}
}

// GenerateToken creates a signed JWT for the given user with the specified scopes.
func (s *TokenService) GenerateToken(username string, scopes []TokenScope) (string, error) {
	now := time.Now()

	claims := CustomClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.serviceName,
			Subject:   username,
			Audience:  jwt.ClaimStrings{s.serviceName},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.expiry)),
		},
		Access: scopes,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(s.secret)
	if err != nil {
		return "", fmt.Errorf("sign token: %w", err)
	}

	return signed, nil
}

// ValidateToken validates a JWT and returns the claims.
func (s *TokenService) ValidateToken(tokenStr string) (*CustomClaims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &CustomClaims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return s.secret, nil
	})

	if err != nil {
		return nil, fmt.Errorf("parse token: %w", err)
	}

	claims, ok := token.Claims.(*CustomClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token claims")
	}

	return claims, nil
}

// ParseScope parses a Docker registry scope string into TokenScope entries.
// Format: "repository:library/nginx:pull,push"
func ParseScope(scopeStr string) []TokenScope {
	if scopeStr == "" {
		return nil
	}

	parts := strings.Split(scopeStr, ":")
	if len(parts) < 2 {
		return nil
	}

	scope := TokenScope{
		Type: parts[0],
		Name: parts[1],
	}

	if len(parts) >= 3 {
		scope.Actions = strings.Split(parts[2], ",")
	}

	return []TokenScope{scope}
}

// ScopeString formats TokenScope entries into a Docker registry scope string.
func ScopeString(scopes []TokenScope) string {
	if len(scopes) == 0 {
		return ""
	}

	var parts []string
	for _, s := range scopes {
		actions := strings.Join(s.Actions, ",")
		part := fmt.Sprintf("%s:%s:%s", s.Type, s.Name, actions)
		parts = append(parts, part)
	}

	return strings.Join(parts, " ")
}

// HasScope checks if the claims grant the given action on a repository scope.
func (c *CustomClaims) HasScope(repository, action string) bool {
	for _, a := range c.Access {
		if a.Type == "repository" && a.Name == repository {
			for _, act := range a.Actions {
				if act == action {
					return true
				}
			}
		}
	}
	return false
}
