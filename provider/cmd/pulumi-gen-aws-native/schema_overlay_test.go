// Copyright 2026, Pulumi Corporation.

//nolint:goconst // Repeated literals keep test fixtures readable.
package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplySchemaOverlay(t *testing.T) {
	t.Run("fills missing top-level and nested definition fields", func(t *testing.T) {
		raw := []byte(`{
			"typeName": "AWS::CloudFront::OriginRequestPolicy",
			"definitions": {
				"HeadersConfig": {
					"type": "object",
					"properties": {
						"Headers": {
							"type": "array",
							"items": { "type": "string" }
						}
					}
				}
			},
			"properties": {
				"Name": { "type": "string" }
			}
		}`)

		overlay := map[string]ResourceSchemaOverlay{
			"AWS::CloudFront::OriginRequestPolicy": {
				"/definitions/HeadersConfig/properties/Headers": {
					Fields: map[string]any{"insertionOrder": false},
				},
				"/properties/Name": {
					Fields: map[string]any{"minLength": 1, "maxLength": 64},
				},
			},
		}

		updated, matched, redundant, err := applySchemaOverlay(raw, overlay)
		require.NoError(t, err)
		assert.Equal(t, "AWS::CloudFront::OriginRequestPolicy", matched)
		assert.Empty(t, redundant)

		// Verify jsschema.Read picks up both standard fields and Extras.
		tempPath := filepath.Join(t.TempDir(), "schema.json")
		require.NoError(t, os.WriteFile(tempPath, updated, 0o600))
		parsed, _ := readJSONSchema(tempPath, nil)

		nameProp := parsed.Properties["Name"]
		require.NotNil(t, nameProp)
		assert.Equal(t, 1, nameProp.MinLength.Val)
		assert.Equal(t, 64, nameProp.MaxLength.Val)

		headersDef := parsed.Definitions["HeadersConfig"]
		require.NotNil(t, headersDef)
		headersProp := headersDef.Properties["Headers"]
		require.NotNil(t, headersProp)
		assert.Equal(t, false, headersProp.Extras["insertionOrder"])
	})

	t.Run("does not overwrite existing upstream fields and distinguishes matches from overrides", func(t *testing.T) {
		raw := []byte(`{
			"typeName": "AWS::IAM::Role",
			"properties": {
				"RoleName": {
					"type": "string",
					"minLength": 1,
					"maxLength": 100
				}
			}
		}`)

		overlay := map[string]ResourceSchemaOverlay{
			"AWS::IAM::Role": {
				"/properties/RoleName": {
					Fields: map[string]any{"minLength": 1, "maxLength": 64},
				},
			},
		}

		updated, matched, notes, err := applySchemaOverlay(raw, overlay)
		require.NoError(t, err)
		assert.Equal(t, "AWS::IAM::Role", matched)
		assert.Equal(t, raw, updated)
		assert.Equal(t, []string{
			"warning: upstream value (100) overrides schema overlay (64): " +
				"AWS::IAM::Role /properties/RoleName.maxLength",
			"note: schema overlay entry already matches upstream and can be pruned: " +
				"AWS::IAM::Role /properties/RoleName.minLength",
		}, notes)
	})

	t.Run("unmatched resource passes through unchanged", func(t *testing.T) {
		raw := []byte(`{"typeName": "AWS::S3::Bucket", "properties": {}}`)
		overlay := map[string]ResourceSchemaOverlay{
			"AWS::IAM::Role": {
				"/properties/RoleName": {
					Fields: map[string]any{"maxLength": 64},
				},
			},
		}

		updated, matched, redundant, err := applySchemaOverlay(raw, overlay)
		require.NoError(t, err)
		assert.Empty(t, matched)
		assert.Empty(t, redundant)
		assert.Equal(t, raw, updated)
	})

	t.Run("missing target pointer returns error", func(t *testing.T) {
		raw := []byte(`{"typeName": "AWS::IAM::Role", "properties": {}}`)
		overlay := map[string]ResourceSchemaOverlay{
			"AWS::IAM::Role": {
				"/properties/DoesNotExist": {
					Fields: map[string]any{"maxLength": 64},
				},
			},
		}

		_, _, _, err := applySchemaOverlay(raw, overlay)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "DoesNotExist")
	})

	t.Run("rejects unknown fields in overlay file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "overlay.json")
		require.NoError(t, os.WriteFile(path, []byte(`{
			"resources": {
				"AWS::IAM::Role": {
					"/properties/RoleName": {
						"field": {"maxLength": 64}
					}
				}
			}
		}`), 0o600))

		_, err := readSchemaOverlay(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown field")
	})

	t.Run("validates repository meta/schema-overlay.json", func(t *testing.T) {
		overlayPath := filepath.Join("..", "..", "..", "meta", "schema-overlay.json")
		overlay, err := readSchemaOverlay(overlayPath)
		require.NoError(t, err)
		assert.Contains(t, overlay, "AWS::IAM::Role")
		assert.Contains(t, overlay, "AWS::CloudFront::OriginRequestPolicy")
		assert.Contains(t, overlay, "AWS::CloudFront::Distribution")
	})
}
