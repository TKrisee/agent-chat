package credential

import "context"

const systemService = "Agent Chat"

func validSystemInput(ctx context.Context, account string, data []byte) error {
	return validSystemInputLimit(ctx, account, data, 2048)
}

func validSystemInputLimit(ctx context.Context, account string, data []byte, valueLimit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(account) == 0 || len(account) > 160 || len(data) > valueLimit {
		return ErrUnavailable
	}
	for i := range len(account) {
		if account[i] < '!' || account[i] > '~' {
			return ErrUnavailable
		}
	}
	for _, b := range data {
		if b < ' ' || b > '~' {
			return ErrUnavailable
		}
	}
	return nil
}
