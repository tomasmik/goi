package mining

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/tomasmik/goi/internal/inputcheck"
	"github.com/tomasmik/goi/internal/textnorm"
)

const (
	maxExpressionRunes = 256
	maxContextRunes    = 2000
	maxTitleRunes      = 300
)

type validatedCapture struct {
	rawText                string
	expression             string
	normalizedExpression   string
	contextText            string
	sourceKind             SourceKind
	sourceTitle            string
	sourceURL              string
	sourcePositionMS       *int64
	suggestedEntrySequence *int64
	captureNonce           string
}

func validateCreate(input CreateInput) (validatedCapture, error) {
	rawText, err := cleanText(input.RawText, maxExpressionRunes, "captured text")
	if err != nil {
		return validatedCapture{}, err
	}
	expression, err := cleanText(input.Expression, maxExpressionRunes, "expression")
	if err != nil {
		return validatedCapture{}, err
	}
	if rawText == "" {
		rawText = expression
	}
	if expression == "" {
		expression = rawText
	}
	if expression == "" {
		return validatedCapture{}, validationError("expression is required")
	}
	if rawText == "" {
		return validatedCapture{}, validationError("captured text is required")
	}
	common, err := validateEditable(UpdateInput{
		Expression:       expression,
		ContextText:      input.ContextText,
		SourceKind:       input.SourceKind,
		SourceTitle:      input.SourceTitle,
		SourceURL:        input.SourceURL,
		SourcePositionMS: input.SourcePositionMS,
	})
	if err != nil {
		return validatedCapture{}, err
	}
	nonce, err := validateNonce(input.CaptureNonce)
	if err != nil {
		return validatedCapture{}, err
	}
	common.rawText = rawText
	if input.SuggestedEntrySequence != nil && *input.SuggestedEntrySequence <= 0 {
		return validatedCapture{}, validationError("suggested dictionary entry is invalid")
	}
	common.suggestedEntrySequence = inputcheck.CopyInt64(input.SuggestedEntrySequence)
	common.captureNonce = nonce
	return common, nil
}

func validateUpdate(input UpdateInput) (validatedCapture, error) {
	return validateEditable(input)
}

func validateEditable(input UpdateInput) (validatedCapture, error) {
	expression, err := cleanText(input.Expression, maxExpressionRunes, "expression")
	if err != nil {
		return validatedCapture{}, err
	}
	if expression == "" {
		return validatedCapture{}, validationError("expression is required")
	}
	contextText, err := cleanText(input.ContextText, maxContextRunes, "context")
	if err != nil {
		return validatedCapture{}, err
	}
	sourceTitle, err := cleanText(input.SourceTitle, maxTitleRunes, "source title")
	if err != nil {
		return validatedCapture{}, err
	}
	sourceKind := input.SourceKind
	if sourceKind == "" {
		sourceKind = SourceManual
	}
	if !validSourceKind(sourceKind) {
		return validatedCapture{}, validationError("source kind is invalid")
	}
	sourceURL, err := cleanSourceURL(input.SourceURL)
	if err != nil {
		return validatedCapture{}, err
	}
	if input.SourcePositionMS != nil && *input.SourcePositionMS < 0 {
		return validatedCapture{}, validationError("source position cannot be negative")
	}
	return validatedCapture{
		expression:           expression,
		normalizedExpression: textnorm.Normalize(expression),
		contextText:          contextText,
		sourceKind:           sourceKind,
		sourceTitle:          sourceTitle,
		sourceURL:            sourceURL,
		sourcePositionMS:     inputcheck.CopyInt64(input.SourcePositionMS),
	}, nil
}

func cleanText(value string, maxRunes int, name string) (string, error) {
	cleaned, err := inputcheck.Text(value, maxRunes, name)
	if err != nil {
		return "", validationError(err.Error())
	}
	return cleaned, nil
}

func cleanSourceURL(value string) (string, error) {
	cleaned, err := inputcheck.SourceURL(value)
	if err != nil {
		return "", validationError(err.Error())
	}
	return cleaned, nil
}

func validateNonce(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 16 {
		return "", validationError("capture nonce must be a 128-bit hexadecimal value")
	}
	return value, nil
}

func validSourceKind(value SourceKind) bool {
	switch value {
	case SourceManual, SourceWeb, SourceVideo, SourceEbook, SourceOther:
		return true
	default:
		return false
	}
}

func RequestHash(input CreateInput) (string, error) {
	validated, err := validateCreate(input)
	if err != nil {
		return "", err
	}
	return requestHash(validated), nil
}

func requestHash(input validatedCapture) string {
	hash := sha256.New()
	fields := []string{
		input.rawText,
		input.expression,
		input.contextText,
		string(input.sourceKind),
		input.sourceTitle,
		input.sourceURL,
	}
	if input.sourcePositionMS == nil {
		fields = append(fields, "-")
	} else {
		fields = append(fields, strconv.FormatInt(*input.sourcePositionMS, 10))
	}
	if input.suggestedEntrySequence == nil {
		fields = append(fields, "-")
	} else {
		fields = append(fields, strconv.FormatInt(*input.suggestedEntrySequence, 10))
	}
	for _, field := range fields {
		hash.Write([]byte(strconv.Itoa(len(field))))
		hash.Write([]byte{':'})
		hash.Write([]byte(field))
	}
	return hex.EncodeToString(hash.Sum(nil))
}
