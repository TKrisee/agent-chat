package server

import (
	"context"

	"github.com/TKrisee/slop-machine/internal/githubpr"
)

// GitHubPullRequests reads and updates pull requests with the token from the
// GitHub MCP device sign-in. It is never given to an agent.
func (o *MCPOAuth) GitHubPullRequests() githubpr.Service {
	return githubpr.New(func(ctx context.Context) (string, error) {
		id, err := o.database.MCPSignedInServer(ctx, githubMCPURL)
		if err != nil {
			return "", err
		}
		token, err := o.refresh(ctx, id, githubMCPURL)
		if err != nil || token == nil {
			return "", err
		}
		return token.AccessToken, nil
	})
}
