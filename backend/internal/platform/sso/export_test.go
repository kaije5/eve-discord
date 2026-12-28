package sso

import "context"

// ValidateForTest validates a token against the published key set, for tests of the claim rules.
func (c *Client) ValidateForTest(ctx context.Context, jwt string) (Identity, error) {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return Identity{}, err
	}
	ident, _, err := c.validate(ctx, jwt, m.JWKSURI)
	return ident, err
}
