package codexruntime

import (
	"encoding/base64"
	"errors"
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func extractedProductChoice(values []string) (*runtimeapi.ProductChoice, error) {
	if values[30] == "" && values[31] == "" && values[32] == "" && values[33] == "" {
		return nil, nil
	}
	minimum, err := strconv.Atoi(values[31])
	if err != nil {
		return nil, err
	}
	maximum, err := strconv.Atoi(values[32])
	if err != nil {
		return nil, err
	}
	choice := &runtimeapi.ProductChoice{Mode: values[30], MinSelections: minimum, MaxSelections: maximum}
	for _, entry := range strings.Split(values[33], ",") {
		optionID, label, ok := strings.Cut(entry, ":")
		if !ok {
			return nil, errors.New("malformed choice option")
		}
		id, err := base64.StdEncoding.DecodeString(optionID)
		if err != nil {
			return nil, err
		}
		text, err := base64.StdEncoding.DecodeString(label)
		if err != nil {
			return nil, err
		}
		choice.Options = append(choice.Options, runtimeapi.ProductChoiceOption{ID: string(id), Label: string(text)})
	}
	return choice, nil
}
