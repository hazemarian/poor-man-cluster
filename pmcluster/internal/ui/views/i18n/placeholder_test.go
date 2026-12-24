package i18n

import (
	"regexp"
	"testing"
)

// TF substitutes {0}, {1}, … . A printf verb in a dictionary value is therefore
// printed to the operator verbatim — revision history showed "failed %s · %d
// attempts" for exactly this reason. Guard the whole table in both languages.
func TestDictionaryValuesUseBracePlaceholders(t *testing.T) {
	verb := regexp.MustCompile(`%[sdvq]`)
	for lang, dict := range dicts {
		for key, val := range dict {
			if verb.MatchString(val) {
				t.Errorf("%s %q contains a printf verb: %q (use {0}, {1}, …)", lang, key, val)
			}
		}
	}
}
