//nolint:goconst // Repeated literals keep test and schema fixtures readable.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/mattbaird/jsonpatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
	grpcmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/pulumi/pulumi/pkg/v3/codegen/schema"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/rpcutil/rpcerror"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"

	"github.com/pulumi/pulumi-aws-native/provider/pkg/autonaming"
	"github.com/pulumi/pulumi-aws-native/provider/pkg/client"
	"github.com/pulumi/pulumi-aws-native/provider/pkg/default_tags"
	"github.com/pulumi/pulumi-aws-native/provider/pkg/metadata"
	"github.com/pulumi/pulumi-aws-native/provider/pkg/naming"
	"github.com/pulumi/pulumi-aws-native/provider/pkg/resources"
)

type listTestStream struct {
	ctx          context.Context
	sendErr      error
	sendErrAfter int
	afterSend    func(*pulumirpc.ListResponse)
	responses    []*pulumirpc.ListResponse
}

const (
	testBucketA             = "bucket-a"
	nestedConfigProperty    = "config"
	cfnPoliciesPropertyName = "Policies"

	// Resource type tokens, not credentials.
	classicAWSBucketToken          = "aws:s3/bucket:Bucket"          //nolint:gosec
	classicAWSMissingResourceToken = "aws:missing/resource:Resource" //nolint:gosec
)

func (s *listTestStream) Send(response *pulumirpc.ListResponse) error {
	if s.sendErr != nil && (s.sendErrAfter == 0 || len(s.responses) >= s.sendErrAfter) {
		return s.sendErr
	}
	s.responses = append(s.responses, response)
	if s.afterSend != nil {
		s.afterSend(response)
	}
	return nil
}

func (s *listTestStream) SetHeader(grpcmetadata.MD) error {
	return nil
}

func (s *listTestStream) SendHeader(grpcmetadata.MD) error {
	return nil
}

func (s *listTestStream) SetTrailer(grpcmetadata.MD) {
}

func (s *listTestStream) Context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *listTestStream) SendMsg(any) error {
	return nil
}

func (s *listTestStream) RecvMsg(any) error {
	return nil
}

func listQueryStruct(t *testing.T, props resource.PropertyMap) *structpb.Struct {
	query, err := plugin.MarshalProperties(props, plugin.MarshalOptions{
		Label:        "list.query",
		KeepUnknowns: true,
		KeepSecrets:  true,
	})
	require.NoError(t, err)
	return query
}

func testListableResource(
	cfType string,
	props map[string]metadata.ListHandlerProperty,
	required ...string,
) metadata.CloudAPIResource {
	listProperties := map[string]schema.PropertySpec{}
	irreversibleNames := map[string]string{}
	for cfnName, prop := range props {
		sdkName := naming.ToSdkName(cfnName)
		listProperties[sdkName] = schema.PropertySpec{
			TypeSpec: schema.TypeSpec{Type: prop.Type},
		}
		if naming.ToCfnName(sdkName, nil) != cfnName {
			irreversibleNames[sdkName] = cfnName
		}
	}
	if len(irreversibleNames) == 0 {
		irreversibleNames = nil
	}

	listRequired := make([]string, len(required))
	for i, cfnName := range required {
		listRequired[i] = naming.ToSdkName(cfnName)
	}

	return metadata.CloudAPIResource{
		CfType:         cfType,
		HasListHandler: true,
		ListHandlerSchema: &metadata.ListHandlerSchema{
			Properties: props,
			Required:   required,
		},
		ListInputs: &schema.ObjectTypeSpec{
			Type:       "object",
			Properties: listProperties,
			Required:   listRequired,
		},
		ListIrreversibleNames: irreversibleNames,
	}
}

func TestListRejectsNonListableResource(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType: "AWS::S3::Bucket",
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, &listTestStream{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support List")
}

func TestListRejectsUnknownResource(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSMissingResourceToken}, &listTestStream{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestListReturnsComputedForUnknownQuery(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws:apigateway/stage:Stage": testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
			),
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token: "aws:apigateway/stage:Stage",
		Query: listQueryStruct(t, resource.PropertyMap{
			"restApiId": resource.MakeComputed(resource.NewStringProperty("")),
		}),
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 1)
	assert.NotNil(t, stream.responses[0].GetComputed())
}

func TestListReturnsComputedForUnknownContinuationQuery(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws:apigateway/stage:Stage": testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
				"RestApiId",
			),
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token:             "aws:apigateway/stage:Stage",
		ContinuationToken: "not-validated-before-computed",
		Query: listQueryStruct(t, resource.PropertyMap{
			"restApiId": resource.NewOutputProperty(resource.Output{Known: false}),
		}),
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 1)
	assert.NotNil(t, stream.responses[0].GetComputed())
}

func TestListRejectsQueryWhenListInputsAreEmpty(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:            "AWS::S3::Bucket",
				HasListHandler:    true,
				ListHandlerSchema: &metadata.ListHandlerSchema{},
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	err := provider.List(&pulumirpc.ListRequest{
		Token: classicAWSBucketToken,
		Query: listQueryStruct(t, resource.PropertyMap{
			"name": resource.NewStringProperty(testBucketA),
		}),
	}, &listTestStream{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "List query is not supported")
}

func TestListRejectsInvalidQueryBeforeCloudControl(t *testing.T) {
	tests := []struct {
		name      string
		spec      metadata.CloudAPIResource
		query     resource.PropertyMap
		wantError string
	}{
		{
			name: "nil list handler schema with query",
			spec: metadata.CloudAPIResource{
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
			query: resource.PropertyMap{
				"name": resource.NewStringProperty(testBucketA),
			},
			wantError: "List query is not supported",
		},
		{
			name: "missing required",
			spec: testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
				"RestApiId",
			),
			query:     resource.PropertyMap{},
			wantError: "missing required property restApiId",
		},
		{
			name: "unknown property",
			spec: testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
			),
			query: resource.PropertyMap{
				"restApiId": resource.NewStringProperty("api-123"),
				"unknown":   resource.NewStringProperty("value"),
			},
			wantError: "unknown property unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			provider := &cfnProvider{
				resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
					"aws:apigateway/stage:Stage": tt.spec,
				}},
				customResources: map[string]resources.CustomResource{},
				ccc:             client.NewMockCloudControlClient(ctrl),
			}

			err := provider.List(&pulumirpc.ListRequest{
				Token: "aws:apigateway/stage:Stage",
				Query: listQueryStruct(t, tt.query),
			}, &listTestStream{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestListEmptyQueryAndContinuationUsesProviderToken(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	id1, id2, continuation := testBucketA, "bucket-b", "next-page"
	expectedMaxResults := int32(50)
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{MaxResults: &expectedMaxResults}).
		Return([]string{id1, id2}, &continuation, nil)

	id3 := "bucket-c"
	expectedContinuationMaxResults := int32(48)
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			_ string,
			request client.ListRequest,
		) ([]string, *string, error) {
			assert.Equal(t, &continuation, request.NextToken)
			assert.Equal(t, &expectedContinuationMaxResults, request.MaxResults)
			return []string{id3}, nil, nil
		})

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token:    classicAWSBucketToken,
		PageSize: 75,
		Limit:    50,
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 3)
	assert.Equal(t, id1, stream.responses[0].GetResult().GetId())
	assert.Equal(t, id2, stream.responses[1].GetResult().GetId())
	providerContinuation := stream.responses[2].GetContinuation().GetContinuationToken()
	require.NotEmpty(t, providerContinuation)
	assert.NotEqual(t, continuation, providerContinuation)

	continuationStream := &listTestStream{}
	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		PageSize:          75,
		Limit:             50,
		ContinuationToken: providerContinuation,
	}, continuationStream)

	require.NoError(t, err)
	require.Len(t, continuationStream.responses, 1)
	assert.Equal(t, id3, continuationStream.responses[0].GetResult().GetId())
}

func TestListStoresInitializedSessionBeforeSendingContinuation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	continuation := "next-page"
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{}).
		Return([]string{"bucket-1"}, &continuation, nil)

	stream := &listTestStream{
		afterSend: func(response *pulumirpc.ListResponse) {
			providerToken := response.GetContinuation().GetContinuationToken()
			if providerToken == "" {
				return
			}

			store := provider.ensureListSessions()
			store.mu.Lock()
			defer store.mu.Unlock()
			session := store.sessions[providerToken]
			require.NotNil(t, session)
			assert.Equal(t, int64(1), session.returned)
			assert.Equal(t, continuation, session.cloudControlNextToken)
		},
	}

	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 2)
}

func TestListMaxResults(t *testing.T) {
	tests := []struct {
		name     string
		pageSize int64
		limit    int64
		expected *int32
	}{
		{name: "page size only", pageSize: 25, expected: int32Ptr(25)},
		{name: "limit only", limit: 15, expected: int32Ptr(15)},
		{name: "page size smaller than limit", pageSize: 10, limit: 50, expected: int32Ptr(10)},
		{name: "omitted", expected: nil},
		{name: "limit capped to CloudControl max", limit: 250, expected: int32Ptr(100)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockCCC := client.NewMockCloudControlClient(ctrl)
			provider := &cfnProvider{
				resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
					classicAWSBucketToken: {
						CfType:         "AWS::S3::Bucket",
						HasListHandler: true,
					},
				}},
				customResources: map[string]resources.CustomResource{},
				ccc:             mockCCC,
			}

			mockCCC.EXPECT().
				List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{MaxResults: tt.expected}).
				Return(nil, nil, nil)

			err := provider.List(&pulumirpc.ListRequest{
				Token:    classicAWSBucketToken,
				PageSize: tt.pageSize,
				Limit:    tt.limit,
			}, &listTestStream{})

			require.NoError(t, err)
		})
	}
}

func TestListRejectsInvalidLimitAndPageSize(t *testing.T) {
	tests := []struct {
		name      string
		req       *pulumirpc.ListRequest
		wantError string
	}{
		{
			name: "negative limit",
			req: &pulumirpc.ListRequest{
				Limit: -1,
			},
			wantError: "limit must be >= 0",
		},
		{
			name: "negative page size",
			req: &pulumirpc.ListRequest{
				PageSize: -1,
			},
			wantError: "page_size must be >= 0",
		},
		{
			name: "page size exceeds CloudControl max",
			req: &pulumirpc.ListRequest{
				PageSize: int64(cloudControlListMaxResultsLimit) + 1,
			},
			wantError: "page_size must be <= 100",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&cfnProvider{}).List(tt.req, &listTestStream{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestListContinuationStopsAtLimit(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	firstNextToken, secondNextToken := "next-1", "next-2"
	firstMaxResults := int32(5)
	secondMaxResults := int32(1)
	gomock.InOrder(
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{MaxResults: &firstMaxResults}).
			Return([]string{"bucket-1", "bucket-2", "bucket-3", "bucket-4"}, &firstNextToken, nil),
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::S3::Bucket", gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_ string,
				request client.ListRequest,
			) ([]string, *string, error) {
				assert.Equal(t, &firstNextToken, request.NextToken)
				assert.Equal(t, &secondMaxResults, request.MaxResults)
				return []string{"bucket-5"}, &secondNextToken, nil
			}),
	)

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token:    classicAWSBucketToken,
		PageSize: 20,
		Limit:    5,
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 5)
	providerContinuation := stream.responses[4].GetContinuation().GetContinuationToken()
	require.NotEmpty(t, providerContinuation)

	continuationStream := &listTestStream{}
	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		PageSize:          20,
		Limit:             5,
		ContinuationToken: providerContinuation,
	}, continuationStream)

	require.NoError(t, err)
	require.Len(t, continuationStream.responses, 1)
	assert.Equal(t, "bucket-5", continuationStream.responses[0].GetResult().GetId())

	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		PageSize:          20,
		Limit:             5,
		ContinuationToken: providerContinuation,
	}, &listTestStream{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired continuation_token")
}

func TestListRejectsInvalidContinuation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
	}

	err := provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		ContinuationToken: "missing",
	}, &listTestStream{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired continuation_token")
}

func TestListRejectsExpiredAndInUseContinuation(t *testing.T) {
	tests := []struct {
		name      string
		session   *listSession
		wantError string
	}{
		{
			name: "expired",
			session: &listSession{
				cloudControlNextToken: "next",
				resourceToken:         classicAWSBucketToken,
				lastAccess:            time.Now().Add(-2 * defaultListSessionTTL),
			},
			wantError: "invalid or expired continuation_token",
		},
		{
			name: "in use",
			session: &listSession{
				cloudControlNextToken: "next",
				resourceToken:         classicAWSBucketToken,
				lastAccess:            time.Now(),
				inUse:                 true,
			},
			wantError: "already in use",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			provider := &cfnProvider{
				resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
					classicAWSBucketToken: {
						CfType:         "AWS::S3::Bucket",
						HasListHandler: true,
					},
				}},
				customResources: map[string]resources.CustomResource{},
				ccc:             client.NewMockCloudControlClient(ctrl),
				listSessions:    newListSessionStore(defaultListSessionTTL),
			}
			provider.listSessions.sessions["provider-token"] = tt.session

			err := provider.List(&pulumirpc.ListRequest{
				Token:             classicAWSBucketToken,
				ContinuationToken: "provider-token",
			}, &listTestStream{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestListRejectsContinuationRequestChanges(t *testing.T) {
	tests := []struct {
		name      string
		req       *pulumirpc.ListRequest
		session   *listSession
		wantError string
		resources map[string]metadata.CloudAPIResource
	}{
		{
			name: "changed token",
			//nolint:gosec // The request contains a resource type token, not a credential.
			req: &pulumirpc.ListRequest{
				Token:             "aws:logs/logGroup:LogGroup",
				Limit:             5,
				ContinuationToken: "provider-token",
			},
			session: &listSession{
				cloudControlNextToken: "next",
				resourceToken:         classicAWSBucketToken,
				limit:                 5,
			},
			wantError: "different resource type",
		},
		{
			name: "changed limit",
			req: &pulumirpc.ListRequest{
				Token:             classicAWSBucketToken,
				Limit:             6,
				ContinuationToken: "provider-token",
			},
			session: &listSession{
				cloudControlNextToken: "next",
				resourceToken:         classicAWSBucketToken,
				limit:                 5,
			},
			wantError: "different limit",
		},
		{
			name: "changed query",
			req: &pulumirpc.ListRequest{
				Token:             "aws:apigateway/stage:Stage",
				Limit:             5,
				ContinuationToken: "provider-token",
				Query: listQueryStruct(t, resource.PropertyMap{
					"restApiId": resource.NewStringProperty("api-123"),
				}),
			},
			session: &listSession{
				cloudControlNextToken: "next",
				resourceToken:         "aws:apigateway/stage:Stage",
				queryHash:             "different-query",
				limit:                 5,
			},
			resources: map[string]metadata.CloudAPIResource{
				"aws:apigateway/stage:Stage": testListableResource(
					"AWS::ApiGateway::Stage",
					map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
					"RestApiId",
				),
			},
			wantError: "different query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			resourcesByToken := map[string]metadata.CloudAPIResource{
				classicAWSBucketToken: {
					CfType:         "AWS::S3::Bucket",
					HasListHandler: true,
				},
				"aws:logs/logGroup:LogGroup": {
					CfType:         "AWS::Logs::LogGroup",
					HasListHandler: true,
				},
			}
			for token, resourceSpec := range tt.resources {
				resourcesByToken[token] = resourceSpec
			}
			provider := &cfnProvider{
				resourceMap:     &metadata.CloudAPIMetadata{Resources: resourcesByToken},
				customResources: map[string]resources.CustomResource{},
				ccc:             client.NewMockCloudControlClient(ctrl),
				listSessions:    newListSessionStore(defaultListSessionTTL),
			}
			tt.session.lastAccess = time.Now()
			provider.listSessions.sessions["provider-token"] = tt.session

			err := provider.List(tt.req, &listTestStream{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestListBuffersWhenCloudControlReturnsMoreThanRequested(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	id1, id2 := testBucketA, "bucket-b"
	expectedMaxResults := int32(1)
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{MaxResults: &expectedMaxResults}).
		Return([]string{id1, id2}, nil, nil)

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token:    classicAWSBucketToken,
		PageSize: 1,
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 2)
	assert.Equal(t, id1, stream.responses[0].GetResult().GetId())
	providerContinuation := stream.responses[1].GetContinuation().GetContinuationToken()
	require.NotEmpty(t, providerContinuation)

	continuationStream := &listTestStream{}
	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		PageSize:          1,
		ContinuationToken: providerContinuation,
	}, continuationStream)

	require.NoError(t, err)
	require.Len(t, continuationStream.responses, 1)
	assert.Equal(t, id2, continuationStream.responses[0].GetResult().GetId())
}

func TestListWrapsCloudControlErrorsWithTokenContext(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	expectedErr := errors.New("access denied")
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{}).
		Return(nil, nil, expectedErr)

	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, &listTestStream{})

	require.ErrorIs(t, err, expectedErr)
	assert.Contains(t, err.Error(), classicAWSBucketToken)
	assert.Contains(t, err.Error(), "AWS::S3::Bucket")
}

func TestListPropagatesProviderCancellation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	providerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: providerCtx,
			cancel:  cancel,
		},
	}

	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{}).
		DoAndReturn(func(
			ctx context.Context,
			_ string,
			_ client.ListRequest,
		) ([]string, *string, error) {
			cancel()
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for List context cancellation")
			}
			return nil, nil, ctx.Err()
		})

	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, &listTestStream{})

	require.ErrorIs(t, err, context.Canceled)
}

func TestListReturnsStreamSendError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	id := testBucketA
	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{}).
		Return([]string{id}, nil, nil)

	sendErr := errors.New("send failed")
	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, &listTestStream{sendErr: sendErr})

	require.ErrorIs(t, err, sendErr)
}

func TestListContinuationSendErrorKeepsOldTokenUsable(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			classicAWSBucketToken: {
				CfType:         "AWS::S3::Bucket",
				HasListHandler: true,
			},
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	firstNextToken, secondNextToken := "next-1", "next-2"
	gomock.InOrder(
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::S3::Bucket", client.ListRequest{}).
			Return([]string{"bucket-1"}, &firstNextToken, nil),
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::S3::Bucket", gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_ string,
				request client.ListRequest,
			) ([]string, *string, error) {
				assert.Equal(t, &firstNextToken, request.NextToken)
				return []string{"bucket-2"}, &secondNextToken, nil
			}),
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::S3::Bucket", gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_ string,
				request client.ListRequest,
			) ([]string, *string, error) {
				assert.Equal(t, &firstNextToken, request.NextToken)
				return []string{"bucket-2"}, nil, nil
			}),
	)

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{Token: classicAWSBucketToken}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 2)
	providerContinuation := stream.responses[1].GetContinuation().GetContinuationToken()

	sendErr := errors.New("send failed")
	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		ContinuationToken: providerContinuation,
	}, &listTestStream{sendErr: sendErr, sendErrAfter: 1})

	require.ErrorIs(t, err, sendErr)

	retryStream := &listTestStream{}
	err = provider.List(&pulumirpc.ListRequest{
		Token:             classicAWSBucketToken,
		ContinuationToken: providerContinuation,
	}, retryStream)

	require.NoError(t, err)
	require.Len(t, retryStream.responses, 1)
	assert.Equal(t, "bucket-2", retryStream.responses[0].GetResult().GetId())
}

func TestListScopedQueryConvertsToCloudFormationCasing(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws:apigateway/stage:Stage": testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{
					"RestApiId":      {Type: "string"},
					"IncludeValues":  {Type: "boolean"},
					"MinimumVersion": {Type: "integer"},
				},
				"RestApiId",
			),
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	mockCCC.EXPECT().
		List(gomock.Any(), "AWS::ApiGateway::Stage", gomock.Any()).
		DoAndReturn(func(
			_ context.Context,
			_ string,
			request client.ListRequest,
		) ([]string, *string, error) {
			require.NotNil(t, request.ResourceModel)
			assert.JSONEq(t, `{"RestApiId":"api-123","IncludeValues":true,"MinimumVersion":2}`, *request.ResourceModel)
			assert.Nil(t, request.NextToken)
			assert.Nil(t, request.MaxResults)
			return nil, nil, nil
		})

	err := provider.List(&pulumirpc.ListRequest{
		Token: "aws:apigateway/stage:Stage",
		Query: listQueryStruct(t, resource.PropertyMap{
			"restApiId": resource.NewOutputProperty(resource.Output{
				Element: resource.MakeSecret(resource.NewStringProperty("api-123")),
				Known:   true,
			}),
			"includeValues":  resource.NewBoolProperty(true),
			"minimumVersion": resource.NewNumberProperty(2),
		}),
	}, &listTestStream{})

	require.NoError(t, err)
}

func TestListScopedQueryContinuation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	provider := &cfnProvider{
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws:apigateway/stage:Stage": testListableResource(
				"AWS::ApiGateway::Stage",
				map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
				"RestApiId",
			),
		}},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
	}

	firstNextToken := "next"
	query := listQueryStruct(t, resource.PropertyMap{
		"restApiId": resource.NewStringProperty("api-123"),
	})
	gomock.InOrder(
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::ApiGateway::Stage", gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_ string,
				request client.ListRequest,
			) ([]string, *string, error) {
				require.NotNil(t, request.ResourceModel)
				assert.JSONEq(t, `{"RestApiId":"api-123"}`, *request.ResourceModel)
				assert.Nil(t, request.NextToken)
				return []string{"stage-1"}, &firstNextToken, nil
			}),
		mockCCC.EXPECT().
			List(gomock.Any(), "AWS::ApiGateway::Stage", gomock.Any()).
			DoAndReturn(func(
				_ context.Context,
				_ string,
				request client.ListRequest,
			) ([]string, *string, error) {
				require.NotNil(t, request.ResourceModel)
				assert.JSONEq(t, `{"RestApiId":"api-123"}`, *request.ResourceModel)
				assert.Equal(t, &firstNextToken, request.NextToken)
				return []string{"stage-2"}, nil, nil
			}),
	)

	stream := &listTestStream{}
	err := provider.List(&pulumirpc.ListRequest{
		Token: "aws:apigateway/stage:Stage",
		Query: query,
	}, stream)

	require.NoError(t, err)
	require.Len(t, stream.responses, 2)
	providerContinuation := stream.responses[1].GetContinuation().GetContinuationToken()
	require.NotEmpty(t, providerContinuation)

	continuationStream := &listTestStream{}
	err = provider.List(&pulumirpc.ListRequest{
		Token:             "aws:apigateway/stage:Stage",
		Query:             query,
		ContinuationToken: providerContinuation,
	}, continuationStream)

	require.NoError(t, err)
	require.Len(t, continuationStream.responses, 1)
	assert.Equal(t, "stage-2", continuationStream.responses[0].GetResult().GetId())
}

func TestListRejectsInvalidQuery(t *testing.T) {
	spec := testListableResource(
		"AWS::ApiGateway::Stage",
		map[string]metadata.ListHandlerProperty{"RestApiId": {Type: "string"}},
		"RestApiId",
	)

	_, err := convertListQueryToCfn(&spec, nil, resource.PropertyMap{})
	require.ErrorContains(t, err, "missing required property restApiId")

	_, err = convertListQueryToCfn(&spec, nil, resource.PropertyMap{
		"restApiId": resource.NewStringProperty("api-123"),
		"unknown":   resource.NewStringProperty("value"),
	})
	require.ErrorContains(t, err, "unknown property unknown")

}

func TestConfigure(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	t.Run("No AutoNaming Config", func(t *testing.T) {
		req := &pulumirpc.ConfigureRequest{
			//nolint:staticcheck // ConfigureRequest variables remain the provider's config source.
			Variables: map[string]string{
				"aws-native:config:skipCredentialsValidation": "true",
				"aws-native:config:region":                    "us-west-2",
			},
		}

		_, err := provider.Configure(ctx, req)
		assert.NoError(t, err)

		assert.Nil(t, provider.autoNamingConfig)
	})

	t.Run("AutoNaming config", func(t *testing.T) {
		req := &pulumirpc.ConfigureRequest{
			//nolint:staticcheck // ConfigureRequest variables remain the provider's config source.
			Variables: map[string]string{
				"aws-native:config:skipCredentialsValidation": "true",
				"aws-native:config:autoNaming":                "{\"autoTrim\": true, \"randomSuffixMinLength\": 5}",
				"aws-native:config:region":                    "us-west-2",
			},
		}

		_, err := provider.Configure(ctx, req)
		assert.NoError(t, err)

		assert.NotNil(t, provider.autoNamingConfig)
		assert.Equal(t, autonaming.ProviderAutoNamingConfig{
			AutoTrim:              true,
			RandomSuffixMinLength: 5,
		}, *provider.autoNamingConfig)
	})

	t.Run("AutoNaming empty", func(t *testing.T) {
		req := &pulumirpc.ConfigureRequest{
			//nolint:staticcheck // ConfigureRequest variables remain the provider's config source.
			Variables: map[string]string{
				"aws-native:config:skipCredentialsValidation": "true",
				"aws-native:config:autoNaming":                "{}",
				"aws-native:config:region":                    "us-west-2",
			},
		}

		_, err := provider.Configure(ctx, req)
		assert.NoError(t, err)

		assert.NotNil(t, provider.autoNamingConfig)
		assert.Equal(t, autonaming.ProviderAutoNamingConfig{}, *provider.autoNamingConfig)
	})

	t.Run("AutoNaming config invalid", func(t *testing.T) {
		req := &pulumirpc.ConfigureRequest{
			//nolint:staticcheck // ConfigureRequest variables remain the provider's config source.
			Variables: map[string]string{
				"aws-native:config:skipCredentialsValidation": "true",
				"aws-native:config:autoNaming":                "autoTrim: true",
				"aws-native:config:region":                    "us-west-2",
			},
		}

		_, err := provider.Configure(ctx, req)
		assert.ErrorContains(t, err, "failed to unmarshal 'autoNaming' config")
	})

	t.Run("S3UsePathStyle config", func(t *testing.T) {
		req := &pulumirpc.ConfigureRequest{
			//nolint:staticcheck // ConfigureRequest variables remain the provider's config source.
			Variables: map[string]string{
				"aws-native:config:skipCredentialsValidation": "true",
				"aws-native:config:s3UsePathStyle":            "true",
				"aws-native:config:region":                    "us-west-2",
			},
		}

		_, err := provider.Configure(ctx, req)
		assert.NoError(t, err)
	})
}

func TestCheckConfig(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	t.Run("s3UsePathStyle is accepted", func(t *testing.T) {
		news, err := plugin.MarshalProperties(resource.PropertyMap{
			"s3UsePathStyle": resource.NewBoolProperty(true),
			"region":         resource.NewStringProperty("us-west-2"),
		}, plugin.MarshalOptions{})
		require.NoError(t, err)

		req := &pulumirpc.CheckRequest{
			News: news,
		}

		resp, err := provider.CheckConfig(ctx, req)
		assert.NoError(t, err)
		assert.Nil(t, resp.Failures)
	})
}

func TestEngineAutonaming(t *testing.T) {
	t.Parallel()

	t.Run("WithoutAutonaming", func(t *testing.T) {
		req := &pulumirpc.CheckRequest{
			RandomSeed: []byte("test-seed"),
		}

		config := engineAutonaming(req)
		assert.Equal(t, []byte("test-seed"), config.RandomSeed)
		assert.Nil(t, config.AutonamingMode)
		assert.Empty(t, config.ProposedName)
	})

	tests := []struct {
		name         string
		mode         pulumirpc.CheckRequest_AutonamingOptions_Mode
		proposedName string
		want         autonaming.EngineAutonamingMode
	}{
		{
			name: "Disable",
			mode: pulumirpc.CheckRequest_AutonamingOptions_DISABLE,
			want: autonaming.EngineAutonamingModeDisable,
		},
		{
			name:         "Enforce",
			mode:         pulumirpc.CheckRequest_AutonamingOptions_ENFORCE,
			proposedName: "test-resource",
			want:         autonaming.EngineAutonamingModeEnforce,
		},
		{
			name:         "Propose",
			mode:         pulumirpc.CheckRequest_AutonamingOptions_PROPOSE,
			proposedName: "test-resource",
			want:         autonaming.EngineAutonamingModePropose,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &pulumirpc.CheckRequest{
				RandomSeed: []byte("test-seed"),
				Autonaming: &pulumirpc.CheckRequest_AutonamingOptions{
					Mode:         tt.mode,
					ProposedName: tt.proposedName,
				},
			}

			config := engineAutonaming(req)
			assert.Equal(t, []byte("test-seed"), config.RandomSeed)
			require.NotNil(t, config.AutonamingMode)
			assert.Equal(t, tt.want, *config.AutonamingMode)
			assert.Equal(t, tt.proposedName, config.ProposedName)
		})
	}
}

func TestCreatePreview(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name: "test-provider",
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws-native:s3:Bucket": {
				CfType: "AWS::S3::Bucket",
				Outputs: map[string]schema.PropertySpec{
					"arn":        {TypeSpec: schema.TypeSpec{Type: "string"}},
					"bucketName": {TypeSpec: schema.TypeSpec{Type: "string"}},
				},
				ReadOnly: []string{"arn", "domainName", "dualStackDomainName", "regionalDomainName", "websiteUrl"},
			},
		}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")

	t.Run("Outputs are computed", func(t *testing.T) {
		req := &pulumirpc.CreateRequest{
			Urn:     string(urn),
			Preview: true,
			Properties: mustMarshalProperties(
				t,
				resource.PropertyMap{"bucketName": resource.NewStringProperty("name")},
			),
			Timeout: float64((5 * time.Minute).Seconds()),
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws-native:s3:Bucket", "name"))

		resp, err := provider.Create(ctx, req)
		assert.NoError(t, err)
		assert.Empty(t, resp.Id)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		require.True(t, props.HasValue("arn"), "Expected 'arn' property in response")
		require.True(t, props.HasValue("bucketName"), "Expected 'bucketName' property in response")
		assert.Equal(t, "name", props["bucketName"].StringValue())
		assert.True(t, props["arn"].IsComputed())
	})

	t.Run("Outputs are computed for custom resource", func(t *testing.T) {
		req := &pulumirpc.CreateRequest{
			Urn:     string(urn),
			Preview: true,
			Properties: mustMarshalProperties(
				t,
				resource.PropertyMap{"bucketName": resource.NewStringProperty("name")},
			),
			Timeout: float64((5 * time.Minute).Seconds()),
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "custom:resource", "name"))

		mockCustomResource.EXPECT().PreviewCustomResourceOutputs().Return(
			resource.PropertyMap{"outputs": resource.MakeComputed(resource.NewStringProperty(""))},
		)

		resp, err := provider.Create(ctx, req)
		assert.NoError(t, err)
		assert.Empty(t, resp.Id)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		require.True(t, props.HasValue("outputs"), "Expected 'outputs' property in response")
		assert.True(t, props["outputs"].IsComputed())
	})
}

func TestUpdatePreview(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name: "test-provider",
		resourceMap: &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{
			"aws-native:s3:Bucket": {
				CfType: "AWS::S3::Bucket",
				Outputs: map[string]schema.PropertySpec{
					"arn":        {TypeSpec: schema.TypeSpec{Type: "string"}},
					"bucketName": {TypeSpec: schema.TypeSpec{Type: "string"}},
				},
				ReadOnly: []string{"arn", "domainName", "dualStackDomainName", "regionalDomainName", "websiteUrl"},
			},
		}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")

	t.Run("Stable outputs appear in preview", func(t *testing.T) {
		req := &pulumirpc.UpdateRequest{
			Urn:     string(urn),
			Preview: true,
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"bucketName": resource.NewStringProperty("name"),
				"arn":        resource.NewStringProperty("bucketArn"),
			}),
			News:    mustMarshalProperties(t, resource.PropertyMap{"bucketName": resource.NewStringProperty("name")}),
			Timeout: float64((5 * time.Minute).Seconds()),
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws-native:s3:Bucket", "name"))

		resp, err := provider.Update(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		require.True(t, props.HasValue("arn"), "Expected 'arn' property in response")
		require.True(t, props.HasValue("bucketName"), "Expected 'bucketName' property in response")
		assert.Equal(t, "name", props["bucketName"].StringValue())
		assert.Equal(t, "bucketArn", props["arn"].StringValue())
	})

	t.Run("custom resource", func(t *testing.T) {
		req := &pulumirpc.UpdateRequest{
			Urn:     string(urn),
			Preview: true,
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"bucketName": resource.NewStringProperty("name"),
				"arn":        resource.NewStringProperty("bucketArn"),
			}),
			News:    mustMarshalProperties(t, resource.PropertyMap{"bucketName": resource.NewStringProperty("name")}),
			Timeout: float64((5 * time.Minute).Seconds()),
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "custom:resource", "name"))

		mockCustomResource.EXPECT().PreviewCustomResourceOutputs().Return(
			resource.PropertyMap{"data": resource.MakeComputed(resource.NewStringProperty(""))},
		)

		resp, err := provider.Update(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		require.True(t, props.HasValue("data"), "Expected 'data' property in response")
		assert.True(t, props["data"].IsComputed())
	})
}

func TestCreate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")
	req := &pulumirpc.CreateRequest{
		Urn:        string(urn),
		Properties: mustMarshalProperties(t, resource.PropertyMap{"my": resource.NewStringProperty("input value")}),
		Timeout:    float64((5 * time.Minute).Seconds()),
	}

	t.Run("CustomResource", func(t *testing.T) {
		mockCustomResource.EXPECT().Create(ctx, urn, gomock.Any(), 5*time.Minute).Return(
			stringPtr("resource-id"), resource.PropertyMap{"foo": resource.NewStringProperty("bar")}, nil,
		)

		resp, err := provider.Create(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, "resource-id", resp.Id)
		assert.NotNil(t, resp.Properties)
	})

	t.Run("CustomResource/Error", func(t *testing.T) {
		mockCustomResource.EXPECT().Create(ctx, urn, gomock.Any(), 5*time.Minute).Return(
			nil, nil, assert.AnError,
		)

		resp, err := provider.Create(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("StandardResource", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Create(ctx, gomock.Any(), "AWS::S3::Bucket", gomock.Any()).Return(
			stringPtr("bucket-id"), map[string]interface{}{"foo": "bar"}, nil,
		)

		resp, err := provider.Create(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, "bucket-id", resp.Id)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		require.True(t, props.HasValue("foo"), "Expected 'foo' property in response")
		assert.Equal(t, "bar", props["foo"].StringValue())
		require.True(t, props.HasValue("__inputs"), "Expected '__inputs' property in response")
		require.True(t, props["__inputs"].IsSecret(), "Expected '__inputs' to be a secret")
		inputs := props["__inputs"].SecretValue().Element.ObjectValue()
		require.True(t, inputs.HasValue("my"), "Expected 'my' property in '__inputs'")
		assert.Equal(t, "input value", inputs["my"].StringValue())
	})

	t.Run("StandardResource/PreservesAnyPropertyKeys", func(t *testing.T) {
		provider.resourceMap.Resources["aws:iam/role:Role"] = metadata.CloudAPIResource{
			CfType: "AWS::IAM::Role",
			Inputs: map[string]schema.PropertySpec{
				"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"awsId": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			IrreversibleNames: map[string]string{
				"awsId": "Id",
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws:iam/role:Role", "name"))
		policyDocument := resource.NewObjectProperty(resource.PropertyMap{
			"Version": resource.NewStringProperty("2012-10-17"),
			"Statement": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"Action": resource.NewStringProperty("sts:AssumeRole"),
				}),
			}),
		})
		req.Properties = mustMarshalProperties(t, resource.PropertyMap{
			"assumeRolePolicyDocument": policyDocument,
		})

		mockCCC.EXPECT().Create(ctx, gomock.Any(), "AWS::IAM::Role", gomock.Any()).Return(
			stringPtr("role-id"),
			map[string]interface{}{
				"Id": "role-output-id",
				"AssumeRolePolicyDocument": map[string]interface{}{
					"Version": "2012-10-17",
					"Statement": []interface{}{
						map[string]interface{}{"Action": "sts:AssumeRole"},
					},
				},
			}, nil,
		)

		resp, err := provider.Create(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "role-output-id", props["awsId"].StringValue())
		doc := props["assumeRolePolicyDocument"].ObjectValue()
		assert.Equal(t, "2012-10-17", doc["Version"].StringValue())
		statement := doc["Statement"].ArrayValue()[0].ObjectValue()
		assert.Equal(t, "sts:AssumeRole", statement["Action"].StringValue())
	})

	t.Run("StandardResource/NotFound", func(t *testing.T) {
		req.Urn = string(resource.NewURN("stack", "project", "parent", "unknown:resource", "name"))

		resp, err := provider.Create(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("StandardResource/Error", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Create(ctx, gomock.Any(), "AWS::S3::Bucket", gomock.Any()).Return(
			nil, nil, assert.AnError,
		)

		resp, err := provider.Create(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("PartialError", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))
		req.Properties = mustMarshalProperties(t, resource.PropertyMap{"my": resource.NewStringProperty("input value")})

		mockCCC.EXPECT().Create(ctx, gomock.Any(), "AWS::S3::Bucket", gomock.Any()).Return(
			stringPtr("bucket-id"), map[string]interface{}{"foo": "bar"}, assert.AnError,
		)

		resp, err := provider.Create(ctx, req)
		assert.Error(t, err)
		resourceStatus, id, ins, outs, resourceErr := parsePluginError(err)

		assert.Nil(t, resp)
		assert.Equal(t, resource.StatusPartialFailure, resourceStatus)
		assert.Equal(t, "bucket-id", id.String())
		assert.Error(t, resourceErr)

		require.NotNil(t, ins)
		require.NotNil(t, outs)
		props := mustUnmarshalProperties(t, outs)

		require.True(t, props.HasValue("foo"), "Expected 'foo' property in response")
		assert.Equal(t, "bar", props["foo"].StringValue())
		require.True(t, props.HasValue("__inputs"), "Expected '__inputs' property in response")
		require.True(t, props["__inputs"].IsSecret(), "Expected '__inputs' to be a secret")
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		require.True(t, checkpoint.HasValue("my"), "Expected 'my' property in '__inputs'")
		assert.Equal(t, "input value", checkpoint["my"].StringValue())

		inputs := mustUnmarshalProperties(t, ins)
		assert.True(t, inputs.DeepEquals(checkpoint), "Expected inputs and checkpoint to be equal")
	})
}

func TestRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")
	req := &pulumirpc.ReadRequest{
		Urn:        string(urn),
		Id:         "resource-id",
		Properties: mustMarshalProperties(t, resource.PropertyMap{"foo": resource.NewStringProperty("bar")}),
	}

	t.Run("CustomResource", func(t *testing.T) {
		mockCustomResource.EXPECT().Read(ctx, urn, "resource-id", gomock.Any(), gomock.Any()).Return(
			resource.PropertyMap{"foo": resource.NewStringProperty("bar")},
			resource.PropertyMap{"foo": resource.NewStringProperty("bar")},
			true,
			nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, "resource-id", resp.Id)
		assert.NotNil(t, resp.Properties)
	})

	t.Run("CustomResource/NotFound", func(t *testing.T) {
		mockCustomResource.EXPECT().Read(ctx, urn, "resource-id", gomock.Any(), gomock.Any()).Return(
			nil,
			nil,
			false,
			nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		assert.Empty(t, resp.Id, "Expected empty ID for non-existent resource")
	})

	t.Run("CustomResource/Error", func(t *testing.T) {
		mockCustomResource.EXPECT().Read(ctx, urn, "resource-id", gomock.Any(), gomock.Any()).Return(
			nil,
			nil,
			false,
			assert.AnError,
		)

		resp, err := provider.Read(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	// In the import case there is no `__inputs` field in the old state.
	t.Run("StandardResource/Import", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName":        {TypeSpec: schema.TypeSpec{Type: "string"}},
				"objectLockEnabled": {TypeSpec: schema.TypeSpec{Type: "boolean"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Read(ctx, "AWS::S3::Bucket", "resource-id").Return(
			map[string]interface{}{
				"bucketName":        "my-bucket",
				"objectLockEnabled": true,
			}, true, nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		assert.Equal(t, "resource-id", resp.Id)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.True(t, props.HasValue("bucketName"), "Expected 'bucketName' property in response")
		assert.Equal(t, "my-bucket", props["bucketName"].StringValue())
		assert.True(t, props.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in response")
		assert.True(t, props["objectLockEnabled"].BoolValue())

		require.NotNil(t, resp.Inputs)
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.True(t, inputs.HasValue("bucketName"), "Expected 'bucketName' property in inputs")
		assert.Equal(t, "my-bucket", inputs["bucketName"].StringValue())
		assert.True(t, inputs.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in inputs")
		assert.True(t, inputs["objectLockEnabled"].BoolValue())
	})

	t.Run("StandardResource/ImportPreservesAnyPropertyKeys", func(t *testing.T) {
		provider.resourceMap.Resources["aws:iam/role:Role"] = metadata.CloudAPIResource{
			CfType: "AWS::IAM::Role",
			Inputs: map[string]schema.PropertySpec{
				"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws:iam/role:Role", "name"))
		req.Properties = mustMarshalProperties(t, resource.PropertyMap{"foo": resource.NewStringProperty("bar")})

		mockCCC.EXPECT().Read(ctx, "AWS::IAM::Role", "resource-id").Return(
			map[string]interface{}{
				"AssumeRolePolicyDocument": map[string]interface{}{
					"Version": "2012-10-17",
					"Statement": []interface{}{
						map[string]interface{}{"Action": "sts:AssumeRole"},
					},
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		doc := props["assumeRolePolicyDocument"].ObjectValue()
		assert.True(t, doc.HasValue("Version"), "Expected Any property key to be preserved")
		assert.Equal(t, "2012-10-17", doc["Version"].StringValue())
		statement := doc["Statement"].ArrayValue()[0].ObjectValue()
		assert.True(t, statement.HasValue("Action"), "Expected nested Any property key to be preserved")
		assert.Equal(t, "sts:AssumeRole", statement["Action"].StringValue())

		require.NotNil(t, resp.Inputs)
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		inputDoc := inputs["assumeRolePolicyDocument"].ObjectValue()
		assert.True(t, inputDoc.HasValue("Version"), "Expected imported inputs to preserve Any property key")
		assert.Equal(t, "2012-10-17", inputDoc["Version"].StringValue())
	})

	t.Run("StandardResource/RestoresWriteOnlyValueUnderSecretParent", func(t *testing.T) {
		const token = "aws-native:test:SecretParent"
		provider.resourceMap.Resources[token] = metadata.CloudAPIResource{
			CfType: "AWS::Test::SecretParent",
			Inputs: map[string]schema.PropertySpec{
				"name":      {TypeSpec: schema.TypeSpec{Type: "string"}},
				"runConfig": {TypeSpec: schema.TypeSpec{Ref: "#/types/aws-native:test:RunConfig"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"name":      {TypeSpec: schema.TypeSpec{Type: "string"}},
				"runConfig": {TypeSpec: schema.TypeSpec{Ref: "#/types/aws-native:test:RunConfig"}},
			},
			WriteOnly: []string{"runConfig/environmentVariables"},
		}
		oldTypes := provider.resourceMap.Types
		t.Cleanup(func() { provider.resourceMap.Types = oldTypes })
		provider.resourceMap.Types = map[string]metadata.CloudAPIType{
			"aws-native:test:RunConfig": {
				Type: "object",
				Properties: map[string]schema.PropertySpec{
					"timeoutInSeconds": {TypeSpec: schema.TypeSpec{Type: "integer"}},
					"environmentVariables": {TypeSpec: schema.TypeSpec{
						Type:                 "object",
						AdditionalProperties: &schema.TypeSpec{Type: "string"},
					}},
				},
			},
		}

		runConfig := resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{
			"timeoutInSeconds": resource.NewNumberProperty(60),
			"environmentVariables": resource.NewObjectProperty(resource.PropertyMap{
				"API_KEY": resource.NewStringProperty("secret-value"),
			}),
		}))
		inputs := resource.PropertyMap{
			"name":      resource.NewStringProperty("canary"),
			"runConfig": runConfig,
		}
		readRequest := &pulumirpc.ReadRequest{
			Urn: string(resource.NewURN("stack", "project", "parent", token, "name")),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"name":      resource.NewStringProperty("canary"),
				"runConfig": runConfig,
				"__inputs":  resource.MakeSecret(resource.NewObjectProperty(inputs)),
			}),
		}

		mockCCC.EXPECT().Read(ctx, "AWS::Test::SecretParent", "resource-id").Return(
			map[string]interface{}{
				"name": "canary",
				"runConfig": map[string]interface{}{
					"timeoutInSeconds": 60,
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, readRequest)
		require.NoError(t, err)
		props := mustUnmarshalProperties(t, resp.Properties)
		refreshedRunConfig := props["runConfig"]
		require.True(t, refreshedRunConfig.IsSecret())
		assert.True(t, refreshedRunConfig.SecretValue().Element.ObjectValue().HasValue("environmentVariables"))

		refreshedInputs := mustUnmarshalProperties(t, resp.Inputs)
		refreshedInputRunConfig := refreshedInputs["runConfig"]
		require.True(t, refreshedInputRunConfig.IsSecret())
		assert.True(t, refreshedInputRunConfig.SecretValue().Element.ObjectValue().HasValue("environmentVariables"))
	})

	t.Run("StandardResource/NotFound", func(t *testing.T) {
		req.Urn = string(resource.NewURN("stack", "project", "parent", "unknown:resource", "name"))

		resp, err := provider.Read(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("StandardResource/Error", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Read(ctx, "AWS::S3::Bucket", "resource-id").Return(
			nil, false, assert.AnError,
		)

		resp, err := provider.Read(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("StandardResource/NoDiff", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName":        {TypeSpec: schema.TypeSpec{Type: "string"}},
				"objectLockEnabled": {TypeSpec: schema.TypeSpec{Type: "boolean"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		inputs := resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("my-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(true),
		}

		req.Properties = mustMarshalProperties(t, resource.PropertyMap{
			"foo":      resource.NewStringProperty("bar"),
			"__inputs": resource.MakeSecret(resource.NewObjectProperty(inputs)),
		})

		mockCCC.EXPECT().Read(ctx, "AWS::S3::Bucket", "resource-id").Return(
			map[string]interface{}{
				"foo":               "bar",
				"bucketName":        "my-bucket",
				"objectLockEnabled": true,
			}, true, nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.True(t, props.HasValue("foo"), "Expected 'foo' property in response")
		assert.Equal(t, "bar", props["foo"].StringValue())

		require.NotNil(t, resp.Inputs)
		inputs = mustUnmarshalProperties(t, resp.Inputs)
		assert.True(t, inputs.HasValue("bucketName"), "Expected 'bucketName' property in inputs")
		assert.Equal(t, "my-bucket", inputs["bucketName"].StringValue())
		assert.True(t, inputs.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in inputs")
		assert.True(t, inputs["objectLockEnabled"].BoolValue())
	})

	t.Run("StandardResource/Diff", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName":        {TypeSpec: schema.TypeSpec{Type: "string"}},
				"objectLockEnabled": {TypeSpec: schema.TypeSpec{Type: "boolean"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		inputs := resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("my-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(true),
		}

		req.Properties = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("my-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(true),
			"__inputs":          resource.MakeSecret(resource.NewObjectProperty(inputs)),
		})

		mockCCC.EXPECT().Read(ctx, "AWS::S3::Bucket", "resource-id").Return(
			map[string]interface{}{
				"foo": "bar",
				// Change the bucket name and object lock status
				"bucketName":        "other-bucket",
				"objectLockEnabled": false,
			}, true, nil,
		)

		resp, err := provider.Read(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.True(t, props.HasValue("bucketName"), "Expected 'bucketName' property in response")
		assert.Equal(t, "other-bucket", props["bucketName"].StringValue())
		assert.True(t, props.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in response")
		assert.False(t, props["objectLockEnabled"].BoolValue())

		require.NotNil(t, resp.Inputs)
		// TODO: Enable those assertions after fixing https://github.com/pulumi/pulumi-aws-native/issues/1796
		// inputs = mustUnmarshalProperties(t, resp.Inputs)
		// assert.True(t, inputs.HasValue("bucketName"), "Expected 'bucketName' property in inputs")
		// assert.Equal(t, "other-bucket", inputs["bucketName"].StringValue())
		// assert.True(t, inputs.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in inputs")
		// assert.False(t, inputs["objectLockEnabled"].BoolValue())
	})
}

func TestUpdate(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")
	req := &pulumirpc.UpdateRequest{
		Urn:     string(urn),
		Id:      "resource-id",
		Olds:    mustMarshalProperties(t, resource.PropertyMap{"my": resource.NewStringProperty("old value")}),
		News:    mustMarshalProperties(t, resource.PropertyMap{"my": resource.NewStringProperty("new value")}),
		Timeout: float64((5 * time.Minute).Seconds()),
	}

	t.Run("CustomResource", func(t *testing.T) {
		mockCustomResource.EXPECT().
			Update(ctx, urn, "resource-id", gomock.Any(), gomock.Any(), gomock.Any(), 5*time.Minute).
			Return(
				resource.PropertyMap{"foo": resource.NewStringProperty("bar")}, nil,
			)

		resp, err := provider.Update(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.True(t, props.HasValue("foo"), "Expected 'foo' property in response")
		assert.Equal(t, "bar", props["foo"].StringValue())
	})

	t.Run("CustomResource/Error", func(t *testing.T) {
		mockCustomResource.EXPECT().
			Update(ctx, urn, "resource-id", gomock.Any(), gomock.Any(), gomock.Any(), 5*time.Minute).
			Return(
				nil, assert.AnError,
			)

		resp, err := provider.Update(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

	t.Run("StandardResource", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName":        {TypeSpec: schema.TypeSpec{Type: "string"}},
				"objectLockEnabled": {TypeSpec: schema.TypeSpec{Type: "boolean"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		inputs := resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("new-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(false),
		}
		oldInputs := resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("my-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(true),
		}
		req.News = mustMarshalProperties(t, inputs)

		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName":        resource.NewStringProperty("my-bucket"),
			"objectLockEnabled": resource.NewBoolProperty(true),
			"__inputs":          resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
		})

		mockCCC.EXPECT().
			Update(ctx, gomock.Any(), "AWS::S3::Bucket", "resource-id", jsonPatchEquals([]jsonpatch.JsonPatchOperation{
				{Operation: "replace", Path: "/BucketName", Value: "new-bucket"},
				{Operation: "replace", Path: "/ObjectLockEnabled", Value: false},
			})).
			Return(
				map[string]interface{}{
					// Change the bucket name and object lock status according to the inputs
					"bucketName":        resource.NewStringProperty("new-bucket"),
					"objectLockEnabled": resource.NewBoolProperty(false),
				}, nil,
			)

		resp, err := provider.Update(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.True(t, props.HasValue("bucketName"), "Expected 'bucketName' property in response")
		assert.Equal(t, "new-bucket", props["bucketName"].StringValue())
		assert.True(t, props.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in response")
		assert.False(t, props["objectLockEnabled"].BoolValue())

		require.True(t, props.HasValue("__inputs"), "Expected '__inputs' property in response")
		require.True(t, props["__inputs"].IsSecret(), "Expected '__inputs' to be a secret")
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		require.True(t, checkpoint.HasValue("bucketName"), "Expected 'bucketName' property in '__inputs'")
		assert.Equal(t, "new-bucket", checkpoint["bucketName"].StringValue())
		require.True(t, checkpoint.HasValue("objectLockEnabled"), "Expected 'objectLockEnabled' property in '__inputs'")
		assert.False(t, checkpoint["objectLockEnabled"].BoolValue())
	})

	t.Run("StandardResource/PreservesAnyPropertyKeys", func(t *testing.T) {
		provider.resourceMap.Resources["aws:iam/role:Role"] = metadata.CloudAPIResource{
			CfType: "AWS::IAM::Role",
			Inputs: map[string]schema.PropertySpec{
				"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"awsId": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			IrreversibleNames: map[string]string{
				"awsId": "Id",
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws:iam/role:Role", "name"))
		oldPolicyDocument := resource.NewObjectProperty(resource.PropertyMap{
			"Version": resource.NewStringProperty("2012-10-17"),
		})
		newPolicyDocument := resource.NewObjectProperty(resource.PropertyMap{
			"Version": resource.NewStringProperty("2012-10-17"),
			"Statement": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"Action": resource.NewStringProperty("sts:AssumeRole"),
				}),
			}),
		})
		req.News = mustMarshalProperties(t, resource.PropertyMap{
			"assumeRolePolicyDocument": newPolicyDocument,
		})
		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"assumeRolePolicyDocument": oldPolicyDocument,
			"__inputs": resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{
				"assumeRolePolicyDocument": oldPolicyDocument,
			})),
		})

		mockCCC.EXPECT().Update(ctx, gomock.Any(), "AWS::IAM::Role", "resource-id", gomock.Any()).Return(
			map[string]interface{}{
				"Id": "role-output-id",
				"AssumeRolePolicyDocument": map[string]interface{}{
					"Version": "2012-10-17",
					"Statement": []interface{}{
						map[string]interface{}{"Action": "sts:AssumeRole"},
					},
				},
			}, nil,
		)

		resp, err := provider.Update(ctx, req)
		assert.NoError(t, err)
		require.NotNil(t, resp.Properties)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "role-output-id", props["awsId"].StringValue())
		doc := props["assumeRolePolicyDocument"].ObjectValue()
		assert.Equal(t, "2012-10-17", doc["Version"].StringValue())
		statement := doc["Statement"].ArrayValue()[0].ObjectValue()
		assert.Equal(t, "sts:AssumeRole", statement["Action"].StringValue())
	})

	t.Run("StandardResource/ActualBaselineRepairDrift", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"bucketName": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))
		req.News = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName": resource.NewStringProperty("desired-bucket"),
		})
		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName": resource.NewStringProperty("actual-drifted-bucket"),
			"__inputs": resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{
				"bucketName": resource.NewStringProperty("desired-bucket"),
			})),
		})

		mockCCC.EXPECT().
			Update(ctx, gomock.Any(), "AWS::S3::Bucket", "resource-id", jsonPatchEquals([]jsonpatch.JsonPatchOperation{
				{Operation: "replace", Path: "/BucketName", Value: "desired-bucket"},
			})).
			Return(
				map[string]interface{}{
					"bucketName": "desired-bucket",
				}, nil,
			)

		resp, err := provider.Update(ctx, req)
		require.NoError(t, err)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "desired-bucket", props["bucketName"].StringValue())
	})

	t.Run("StandardResource/WriteOnlyResend", func(t *testing.T) {
		provider.resourceMap.Resources["aws:rds/dbInstance:DBInstance"] = metadata.CloudAPIResource{
			CfType: "AWS::RDS::DBInstance",
			Inputs: map[string]schema.PropertySpec{
				"password": {TypeSpec: schema.TypeSpec{Type: "string"}},
				"engine":   {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"engine": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			WriteOnly: []string{"password"},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws:rds/dbInstance:DBInstance", "name"))
		req.News = mustMarshalProperties(t, resource.PropertyMap{
			"password": resource.NewStringProperty("secret"),
			"engine":   resource.NewStringProperty("mysql"),
		})
		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"engine": resource.NewStringProperty("postgres"),
			"__inputs": resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{
				"password": resource.NewStringProperty("secret"),
				"engine":   resource.NewStringProperty("postgres"),
			})),
		})

		mockCCC.EXPECT().
			Update(ctx, gomock.Any(), "AWS::RDS::DBInstance", "resource-id", jsonPatchEquals([]jsonpatch.JsonPatchOperation{
				{Operation: "replace", Path: "/Engine", Value: "mysql"},
				{Operation: "add", Path: "/Password", Value: "secret"},
			})).
			Return(
				map[string]interface{}{
					"engine": "mysql",
				}, nil,
			)

		resp, err := provider.Update(ctx, req)
		require.NoError(t, err)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "mysql", props["engine"].StringValue())
		assert.Equal(t, "secret", props["password"].StringValue())
	})

	t.Run("StandardResource/CreateOnlyWriteOnlyCarriedButNotResent", func(t *testing.T) {
		provider.resourceMap.Resources["aws:rds/dbInstance:DBInstance"] = metadata.CloudAPIResource{
			CfType: "AWS::RDS::DBInstance",
			Inputs: map[string]schema.PropertySpec{
				"password": {TypeSpec: schema.TypeSpec{Type: "string"}},
				"engine":   {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			Outputs: map[string]schema.PropertySpec{
				"engine": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
			WriteOnly:  []string{"password"},
			CreateOnly: []string{"password"},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", "aws:rds/dbInstance:DBInstance", "name"))
		req.News = mustMarshalProperties(t, resource.PropertyMap{
			"password": resource.NewStringProperty("secret"),
			"engine":   resource.NewStringProperty("mysql"),
		})
		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"engine": resource.NewStringProperty("postgres"),
			"__inputs": resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{
				"password": resource.NewStringProperty("secret"),
				"engine":   resource.NewStringProperty("postgres"),
			})),
		})

		mockCCC.EXPECT().
			Update(ctx, gomock.Any(), "AWS::RDS::DBInstance", "resource-id", jsonPatchEquals([]jsonpatch.JsonPatchOperation{
				{Operation: "replace", Path: "/Engine", Value: "mysql"},
			})).
			Return(
				map[string]interface{}{
					"engine": "mysql",
				}, nil,
			)

		resp, err := provider.Update(ctx, req)
		require.NoError(t, err)
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "mysql", props["engine"].StringValue())
		assert.Equal(t, "secret", props["password"].StringValue())
	})

	t.Run("StandardResource/Error", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
			Inputs: map[string]schema.PropertySpec{
				"bucketName": {TypeSpec: schema.TypeSpec{Type: "string"}},
			},
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))
		req.News = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName": resource.NewStringProperty("new-bucket"),
		})
		req.Olds = mustMarshalProperties(t, resource.PropertyMap{
			"bucketName": resource.NewStringProperty("old-bucket"),
			"__inputs": resource.MakeSecret(
				resource.NewObjectProperty(
					resource.PropertyMap{"bucketName": resource.NewStringProperty("old-bucket")},
				),
			),
		})

		mockCCC.EXPECT().
			Update(ctx, gomock.Any(), "AWS::S3::Bucket", "resource-id", jsonPatchEquals([]jsonpatch.JsonPatchOperation{
				{Operation: "replace", Path: "/BucketName", Value: "new-bucket"},
			})).
			Return(
				nil, assert.AnError,
			)

		resp, err := provider.Update(ctx, req)
		assert.Error(t, err)
		assert.Nil(t, resp)
	})

}

func TestStandardResourceDiffUsesActualOutputBaseline(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name: "test-provider",
		resourceMap: &metadata.CloudAPIMetadata{
			Resources: map[string]metadata.CloudAPIResource{
				"aws:rds/dbInstance:DBInstance": {
					CfType:       "AWS::RDS::DBInstance",
					TagsProperty: "tags",
					Inputs: map[string]schema.PropertySpec{
						"backupTarget": {TypeSpec: schema.TypeSpec{Type: "string"}},
						"engine":       {TypeSpec: schema.TypeSpec{Type: "string"}},
						"password":     {TypeSpec: schema.TypeSpec{Type: "string"}},
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:                 "object",
								AdditionalProperties: &schema.TypeSpec{Type: "string"},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"backupTarget": {TypeSpec: schema.TypeSpec{Type: "string"}},
						"engine":       {TypeSpec: schema.TypeSpec{Type: "string"}},
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:                 "object",
								AdditionalProperties: &schema.TypeSpec{Type: "string"},
							},
						},
					},
					WriteOnly: []string{"password"},
				},
				"aws:logs/logGroup:LogGroup": {
					CfType:       "AWS::Logs::LogGroup",
					TagsProperty: "tags",
					TagsStyle:    default_tags.TagsStyleKeyValueArray,
					Inputs: map[string]schema.PropertySpec{
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:index:Tag"},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:index:Tag"},
							},
						},
					},
				},
				"aws:iam:Role": {
					CfType: "AWS::IAM::Role",
					Inputs: map[string]schema.PropertySpec{
						"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policies": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:iam:RolePolicy"},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policies": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:iam:RolePolicy"},
							},
						},
					},
					UnorderedCollections: []string{"policies"},
					CreateOnly:           []string{"policies/*/policyName"},
				},
			},
			Types: map[string]metadata.CloudAPIType{
				"aws-native:index:Tag": {
					Type: "object",
					Properties: map[string]schema.PropertySpec{
						"key":   {TypeSpec: schema.TypeSpec{Type: "string"}},
						"value": {TypeSpec: schema.TypeSpec{Type: "string"}},
					},
				},
				"aws-native:iam:RolePolicy": {
					Type: "object",
					Properties: map[string]schema.PropertySpec{
						"policyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policyName":     {TypeSpec: schema.TypeSpec{Type: "string"}},
					},
				},
			},
		},
		customResources: map[string]resources.CustomResource{},
		ccc:             client.NewMockCloudControlClient(ctrl),
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}
	urn := resource.NewURN("stack", "project", "parent", "aws:rds/dbInstance:DBInstance", "name")

	t.Run("external drift on managed input reports diff", func(t *testing.T) {
		oldInputs := resource.PropertyMap{"engine": resource.NewStringProperty("abc")}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"engine":   resource.NewStringProperty("xyz"),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, oldInputs),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("newly visible optional computed default is ignored when unowned", func(t *testing.T) {
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("region"),
				"__inputs":     resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{})),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("user starts managing same optional computed value without cloud operation", func(t *testing.T) {
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("region"),
				"__inputs":     resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{})),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("region"),
			}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("user starts managing different optional computed value reports diff", func(t *testing.T) {
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("region"),
				"__inputs":     resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{})),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("local"),
			}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("owned tag map drift reports diff", func(t *testing.T) {
		desiredTags := resource.PropertyMap{
			"tags": resource.NewObjectProperty(resource.PropertyMap{
				"owner": resource.NewStringProperty("team"),
			}),
		}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"tags": resource.NewObjectProperty(resource.PropertyMap{
					"owner": resource.NewStringProperty("team"),
					"extra": resource.NewStringProperty("external"),
				}),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(desiredTags)),
			}),
			News: mustMarshalProperties(t, desiredTags),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("aws managed tag in actual baseline does not report diff", func(t *testing.T) {
		desiredTags := resource.PropertyMap{
			"tags": resource.NewObjectProperty(resource.PropertyMap{
				"owner": resource.NewStringProperty("team"),
			}),
		}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"tags": resource.NewObjectProperty(resource.PropertyMap{
					"owner":       resource.NewStringProperty("team"),
					"aws:managed": resource.NewStringProperty("external"),
				}),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(desiredTags)),
			}),
			News: mustMarshalProperties(t, desiredTags),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("key value array tag reorder in actual baseline does not report diff", func(t *testing.T) {
		arrayURN := resource.NewURN("stack", "project", "parent", "aws:logs/logGroup:LogGroup", "name")
		oldTags := resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Environment"),
				"value": resource.NewStringProperty("prod"),
			}),
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Name"),
				"value": resource.NewStringProperty("my-resource"),
			}),
		})
		actualTags := resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Name"),
				"value": resource.NewStringProperty("my-resource"),
			}),
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Environment"),
				"value": resource.NewStringProperty("prod"),
			}),
		})
		desiredTags := resource.PropertyMap{"tags": oldTags}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(arrayURN),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"tags":     actualTags,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(desiredTags)),
			}),
			News: mustMarshalProperties(t, desiredTags),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("legacy unordered IAM policy order with create-only children does not report diff", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		awsOrder := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("A"),
			testRolePolicy("B"),
		})
		programOrder := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("B"),
			testRolePolicy("A"),
		})
		oldInputs := resource.PropertyMap{"policies": awsOrder}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(roleURN),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"policies": awsOrder,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{"policies": programOrder}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("unordered IAM policy create-only membership change reports diff", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		awsOrder := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("A"),
			testRolePolicy("B"),
		})
		oldInputs := resource.PropertyMap{"policies": awsOrder}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(roleURN),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"policies": awsOrder,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{
				"policies": resource.NewArrayProperty([]resource.PropertyValue{
					testRolePolicy("B"),
					testRolePolicy("C"),
				}),
			}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("mixed legacy unordered order retains real diff", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		awsOrder := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("A"),
			testRolePolicy("B"),
		})
		programOrder := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("B"),
			testRolePolicy("A"),
		})
		oldInputs := resource.PropertyMap{
			"assumeRolePolicyDocument": resource.NewStringProperty(`{"Version":"old"}`),
			"policies":                 awsOrder,
		}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(roleURN),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"assumeRolePolicyDocument": oldInputs["assumeRolePolicyDocument"],
				"policies":                 awsOrder,
				"__inputs":                 resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{
				"assumeRolePolicyDocument": resource.NewStringProperty(`{"Version":"new"}`),
				"policies":                 programOrder,
			}),
		})
		require.NoError(t, err)
		// Pulumi's subsequent positional old-input/new-input fallback may still
		// display the reorder. That mixed-diff behavior is intentionally out of scope.
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("normalized IAM policy document actual baseline does not report diff", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		oldInputs := resource.PropertyMap{
			"assumeRolePolicyDocument": resource.NewStringProperty(`{
				"Version": "2012-10-17",
				"Statement": [{
					"Effect": "Allow",
					"Principal": {"Service": "ec2.amazonaws.com"},
					"Action": "sts:AssumeRole"
				}]
			}`),
			"policies": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"policyName": resource.NewStringProperty("test-policy"),
					"policyDocument": resource.NewObjectProperty(resource.PropertyMap{
						"Version": resource.NewStringProperty("2012-10-17"),
						"Statement": resource.NewArrayProperty([]resource.PropertyValue{
							resource.NewObjectProperty(resource.PropertyMap{
								"Effect":   resource.NewStringProperty("Allow"),
								"Action":   resource.NewStringProperty("*"),
								"Resource": resource.NewStringProperty("*"),
							}),
						}),
					}),
				}),
			}),
		}
		actualOutputs := resource.PropertyMap{
			"assumeRolePolicyDocument": resource.NewObjectProperty(resource.PropertyMap{
				"Version": resource.NewStringProperty("2012-10-17"),
				"Statement": resource.NewArrayProperty([]resource.PropertyValue{
					resource.NewObjectProperty(resource.PropertyMap{
						"Effect": resource.NewStringProperty("Allow"),
						"Principal": resource.NewObjectProperty(
							resource.PropertyMap{"Service": resource.NewStringProperty("ec2.amazonaws.com")},
						),
						"Action": resource.NewStringProperty("sts:AssumeRole"),
					}),
				}),
			}),
			"policies": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"policyName": resource.NewStringProperty("test-policy"),
					"policyDocument": resource.NewObjectProperty(resource.PropertyMap{
						"Version": resource.NewStringProperty("2012-10-17"),
						"Statement": resource.NewArrayProperty([]resource.PropertyValue{
							resource.NewObjectProperty(resource.PropertyMap{
								"Effect": resource.NewStringProperty("Allow"),
								"Action": resource.NewArrayProperty(
									[]resource.PropertyValue{resource.NewStringProperty("*")},
								),
								"Resource": resource.NewStringProperty("*"),
							}),
						}),
					}),
				}),
			}),
		}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(roleURN),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"assumeRolePolicyDocument": actualOutputs["assumeRolePolicyDocument"],
				"policies":                 actualOutputs["policies"],
				"__inputs":                 resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, oldInputs),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("write-only input from checkpoint does not become a diff", func(t *testing.T) {
		oldInputs := resource.PropertyMap{
			"password": resource.NewStringProperty("secret"),
		}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(urn),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, oldInputs),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, resp.Changes)
	})

	t.Run("custom resource uses old input diff fallback", func(t *testing.T) {
		mockCustomResource := resources.NewMockCustomResource(ctrl)
		provider.customResources["custom:resource"] = mockCustomResource
		oldInputs := resource.PropertyMap{"name": resource.NewStringProperty("old")}
		resp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(resource.NewURN("stack", "project", "parent", "custom:resource", "name")),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{
				"name": resource.NewStringProperty("new"),
			}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, resp.Changes)
	})

	t.Run("missing standard spec returns error", func(t *testing.T) {
		_, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(resource.NewURN("stack", "project", "parent", "aws:missing:Resource", "name")),
			Olds: mustMarshalProperties(t, resource.PropertyMap{
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(resource.PropertyMap{})),
			}),
			News: mustMarshalProperties(t, resource.PropertyMap{}),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Resource type aws:missing:Resource not found")
	})
}

// Exercise refresh, engine ignore processing, preview, and an unrelated update
// using generated metadata. Only CloudControl is mocked. Verify the outgoing
// patch preserves live weights by ARN rather than merely suppressing a diff.
func TestListenerRuleIgnoreChangesPreservesWeights(t *testing.T) {
	const resourceType = "aws-native:elasticloadbalancingv2:ListenerRule"
	data, err := os.ReadFile("../../cmd/pulumi-resource-aws-native/metadata.json")
	require.NoError(t, err)
	var meta metadata.CloudAPIMetadata
	require.NoError(t, json.Unmarshal(data, &meta))
	spec := meta.Resources[resourceType]
	require.Contains(t, spec.UnorderedCollections, "actions/*/forwardConfig/targetGroups")

	inputs := func(blueFirst bool, blueWeight, greenWeight int, blueARN string) resource.PropertyMap {
		blue := map[string]interface{}{"targetGroupArn": blueARN, "weight": blueWeight}
		green := map[string]interface{}{"targetGroupArn": "green", "weight": greenWeight}
		groups := []interface{}{blue, green}
		if !blueFirst {
			groups = []interface{}{green, blue}
		}
		return resource.NewPropertyMapFromMap(map[string]interface{}{
			"listenerArn": "listener", "priority": 10,
			"conditions": []interface{}{map[string]interface{}{
				"field": "http-header", "httpHeaderConfig": map[string]interface{}{
					"httpHeaderName": "X-Probe", "values": []interface{}{"one"},
				},
			}},
			"actions": []interface{}{map[string]interface{}{
				"type": "forward", "order": 1,
				"forwardConfig": map[string]interface{}{"targetGroups": groups},
			}},
		})
	}
	weights := func(props resource.PropertyMap) map[string]float64 {
		groups := props["actions"].ArrayValue()[0].ObjectValue()["forwardConfig"].ObjectValue()["targetGroups"].ArrayValue()
		result := map[string]float64{}
		for _, group := range groups {
			obj := group.ObjectValue()
			result[obj["targetGroupArn"].StringValue()] = obj["weight"].NumberValue()
		}
		return result
	}

	weightPaths := []string{"actions[*].forwardConfig.targetGroups[*].weight"}
	indexPaths := []string{
		"actions[0].forwardConfig.targetGroups[0].weight",
		"actions[0].forwardConfig.targetGroups[1].weight",
	}
	collectionPaths := []string{"actions[*].forwardConfig.targetGroups"}
	for _, tc := range []struct {
		name        string
		reorder     bool
		drift       bool
		paths       []string
		replacement bool
		wantBlue    float64
		wantGreen   float64
		wantDiff    bool
	}{
		{"weight drift without reorder", false, true, weightPaths, false, 0, 100, false},
		{"without ignoreChanges weight drift is repaired", true, true, nil, false, 1, 0, true},
		{"reorder without weight drift", true, false, weightPaths, false, 1, 0, false},
		{"reorder and weight drift", true, true, weightPaths, false, 0, 100, false},
		{"explicit indices preserve weights", true, true, indexPaths, false, 0, 100, false},
		{"whole collection preserves weights", true, true, collectionPaths, false, 0, 100, false},
		{"whole collection blocks ARN replacement", true, true, collectionPaths, true, 0, 100, false},
		{"weight only allows ARN replacement", true, true, weightPaths, true, 0, 100, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			ccc := client.NewMockCloudControlClient(ctrl)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := &cfnProvider{name: "test-provider", resourceMap: &meta, ccc: ccc,
				canceler: &cancellationContext{context: ctx, cancel: cancel}}
			urn := resource.NewURN("stack", "project", "", resourceType, "rule")
			old := inputs(true, 1, 0, "blue")
			live := inputs(!tc.reorder, 1, 0, "blue")
			if tc.drift {
				live = inputs(!tc.reorder, 0, 100, "blue")
			}
			cfn, err := naming.SdkToCfn(&spec, meta.Types, live.Mappable())
			require.NoError(t, err)
			ccc.EXPECT().Read(ctx, spec.CfType, "rule-id").Return(cfn, true, nil)
			read, err := p.Read(ctx, &pulumirpc.ReadRequest{Urn: string(urn), Id: "rule-id",
				Properties: mustMarshalProperties(t, resources.CheckpointPropertyMap(old, old))})
			require.NoError(t, err)
			refreshed := mustUnmarshalProperties(t, read.Inputs)
			outputs := mustUnmarshalProperties(t, read.Properties)
			require.Equal(t, live["actions"], outputs["actions"], "outputs retain AWS ordering")
			require.Equal(t, refreshed, resources.ParseCheckpointObject(outputs))
			require.Equal(t, weights(live), weights(refreshed), "refresh must retain live weights by ARN")
			blueARN := "blue"
			if tc.replacement {
				blueARN = "blue-replacement"
			}
			desired := inputs(true, 1, 0, blueARN)
			for _, pattern := range tc.paths {
				path, err := resource.ParsePropertyPath(pattern)
				require.NoError(t, err)
				require.True(t, path.Reset(refreshed, desired), "valid ignore path %s", pattern)
			}
			if !tc.replacement || !tc.wantDiff {
				blueARN = "blue"
			}
			wantWeights := map[string]float64{blueARN: tc.wantBlue, "green": tc.wantGreen}
			require.Equal(t, wantWeights, weights(desired))
			preview, err := p.Diff(ctx, &pulumirpc.DiffRequest{Urn: string(urn), Id: "rule-id",
				Olds: read.Properties, News: mustMarshalProperties(t, desired)})
			require.NoError(t, err)
			if tc.wantDiff {
				require.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, preview.Changes)
			} else {
				require.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, preview.Changes)
			}
			// Change an unrelated condition after the ignore processing.
			desired["conditions"].ArrayValue()[0].ObjectValue()["httpHeaderConfig"].ObjectValue()["values"] =
				resource.NewArrayProperty([]resource.PropertyValue{resource.NewStringProperty("two")})
			ccc.EXPECT().Update(ctx, urn, spec.CfType, "rule-id", gomock.Any()).DoAndReturn(
				func(_ context.Context, _ resource.URN, _, _ string,
					ops []jsonpatch.JsonPatchOperation,
				) (map[string]interface{}, error) {
					// The patch generator updates top-level properties. Apply the
					// relevant operations to live state so unchanged Actions may
					// either be omitted or resent without weakening the weight check.
					patched := live.Copy()
					for _, op := range ops {
						var property string
						switch op.Path {
						case "/Actions":
							property = "Actions"
						case "/Conditions":
							property = "Conditions"
						default:
							continue
						}
						require.Contains(t, []string{"add", "replace"}, op.Operation)
						converted, err := naming.CfnToSdkV2(&spec, meta.Types, map[string]interface{}{property: op.Value})
						require.NoError(t, err)
						for key, value := range resource.NewPropertyMapFromMap(converted) {
							patched[key] = value
						}
					}
					require.Equal(t, wantWeights, weights(patched))
					require.Equal(t, desired["conditions"], patched["conditions"], "the condition edit must reach CloudControl")
					return naming.SdkToCfn(&spec, meta.Types, patched.Mappable())
				})
			updated, err := p.Update(ctx, &pulumirpc.UpdateRequest{Urn: string(urn), Id: "rule-id",
				Olds: read.Properties, News: mustMarshalProperties(t, desired)})
			require.NoError(t, err)
			updatedOutputs := mustUnmarshalProperties(t, updated.Properties)
			require.Equal(t, wantWeights, weights(updatedOutputs))
			require.Equal(t, wantWeights, weights(resources.ParseCheckpointObject(updatedOutputs)))
		})
	}
}

// Repro for PVD-5032. Cloud Control is mocked; this tests the provider's
// checkpoint and outgoing patch, not whether S3 accepts the patch.
func TestS3BucketRefreshWithBackupTag(t *testing.T) {
	const resourceType = "aws-native:s3:Bucket"
	data, err := os.ReadFile("../../cmd/pulumi-resource-aws-native/metadata.json")
	require.NoError(t, err)
	var meta metadata.CloudAPIMetadata
	require.NoError(t, json.Unmarshal(data, &meta))
	spec := meta.Resources[resourceType]
	require.Equal(t, "tags", spec.TagsProperty)
	require.Equal(t, default_tags.TagsStyleKeyValueArray, spec.TagsStyle)
	urn := resource.NewURN("stack", "project", "", resourceType, "bucket")
	tag := func(key string) map[string]any { return map[string]any{"Key": key, "Value": "1"} }
	userTags := func(aValue string) []any {
		return []any{map[string]any{"key": "a", "value": aValue}, map[string]any{"key": "b", "value": "1"}}
	}
	desired := resource.NewPropertyMapFromMap(map[string]any{"tags": userTags("1")})
	for _, tc := range []struct {
		name       string
		tags       []any
		liveAValue string
	}{
		{"reorder only", []any{tag("b"), tag("a")}, "1"},
		{"backup tag first", []any{tag("aws:backup:enabled"), tag("b"), tag("a")}, "1"},
		{"backup tag last", []any{tag("b"), tag("a"), tag("aws:backup:enabled")}, "1"},
		{"backup tag and user drift", []any{
			tag("aws:backup:enabled"), tag("b"), map[string]any{"Key": "a", "Value": "2"},
		}, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ccc := client.NewMockCloudControlClient(gomock.NewController(t))
			p := &cfnProvider{name: "test", resourceMap: &meta, ccc: ccc, canceler: &cancellationContext{context: ctx}}
			live := map[string]any{"Tags": tc.tags}
			ccc.EXPECT().Read(ctx, spec.CfType, "bucket").Return(live, true, nil).Times(2)
			checkpoint := mustMarshalProperties(t, resources.CheckpointPropertyMap(desired, desired))
			var refreshed resource.PropertyMap
			for i := 0; i < 2; i++ {
				read, err := p.Read(ctx, &pulumirpc.ReadRequest{Urn: string(urn), Id: "bucket", Properties: checkpoint})
				require.NoError(t, err)
				checkpoint = read.Properties
				refreshed = mustUnmarshalProperties(t, read.Inputs)
				outputs := mustUnmarshalProperties(t, checkpoint)
				wantOutputs := make([]any, 0, len(tc.tags))
				for _, item := range tc.tags {
					cfnTag := item.(map[string]any)
					wantOutputs = append(wantOutputs, map[string]any{"key": cfnTag["Key"], "value": cfnTag["Value"]})
				}
				assert.Equal(t, wantOutputs, outputs.Mappable()["tags"])
				assert.Equal(t, refreshed, resources.ParseCheckpointObject(outputs))
				assert.ElementsMatch(t, userTags(tc.liveAValue), refreshed.Mappable()["tags"],
					"refresh %d must preserve valid user tags and reflect real drift", i+1)
			}
			diff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
				Urn: string(urn), Id: "bucket", Olds: checkpoint, News: mustMarshalProperties(t, desired),
			})
			require.NoError(t, err)
			if tc.liveAValue == "1" {
				assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, diff.Changes)
			} else {
				assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, diff.Changes, "user tag drift must remain visible")
			}
			// Simulate the engine's whole-property ignoreChanges reset, while changing an unrelated input.
			news := desired.Copy()
			require.True(t, resource.PropertyPath{"tags"}.Reset(refreshed, news))
			news["versioningConfiguration"] = resource.NewObjectProperty(resource.PropertyMap{
				"status": resource.NewStringProperty("Enabled"),
			})
			ccc.EXPECT().Update(ctx, urn, spec.CfType, "bucket", gomock.Any()).DoAndReturn(
				func(_ context.Context, _ resource.URN, _, _ string, ops []jsonpatch.JsonPatchOperation) (map[string]any, error) {
					assert.Len(t, ops, 1, "an unrelated update must not rewrite tags: %+v", ops)
					assert.Contains(t, ops, jsonpatch.JsonPatchOperation{
						Operation: "add", Path: "/VersioningConfiguration", Value: map[string]any{"Status": "Enabled"},
					})
					return live, nil
				})
			_, err = p.Update(ctx, &pulumirpc.UpdateRequest{
				Urn: string(urn), Id: "bucket", Olds: checkpoint, News: mustMarshalProperties(t, news),
			})
			require.NoError(t, err)
		})
	}

	t.Run("create-only keyValueArray tags preserve user tags without diff", func(t *testing.T) {
		const kpType = "aws-native:ec2:KeyPair"
		kpSpec := meta.Resources[kpType]
		require.Equal(t, "tags", kpSpec.TagsProperty)
		require.Equal(t, default_tags.TagsStyleKeyValueArrayCreateOnly, kpSpec.TagsStyle)
		kpURN := resource.NewURN("stack", "project", "", kpType, "keypair")
		kpDesired := resource.NewPropertyMapFromMap(map[string]any{
			"keyName": "my-kp",
			"tags":    userTags("1"),
		})
		ctx := context.Background()
		ccc := client.NewMockCloudControlClient(gomock.NewController(t))
		p := &cfnProvider{name: "test", resourceMap: &meta, ccc: ccc, canceler: &cancellationContext{context: ctx}}
		live := map[string]any{
			"KeyName": "my-kp",
			"Tags":    []any{tag("aws:backup:enabled"), tag("b"), tag("a")},
		}
		ccc.EXPECT().Read(ctx, kpSpec.CfType, "my-kp").Return(live, true, nil).Times(2)
		checkpoint := mustMarshalProperties(t, resources.CheckpointPropertyMap(kpDesired, kpDesired))
		for i := 0; i < 2; i++ {
			read, err := p.Read(ctx, &pulumirpc.ReadRequest{Urn: string(kpURN), Id: "my-kp", Properties: checkpoint})
			require.NoError(t, err)
			checkpoint = read.Properties
			refreshed := mustUnmarshalProperties(t, read.Inputs)
			assert.ElementsMatch(t, userTags("1"), refreshed.Mappable()["tags"],
				"refresh %d must preserve create-only user tags", i+1)
		}
		diff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn: string(kpURN), Id: "my-kp", Olds: checkpoint, News: mustMarshalProperties(t, kpDesired),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, diff.Changes)
	})
}

func TestCloudFrontUnorderedCollectionOverlay(t *testing.T) {
	data, err := os.ReadFile("../../cmd/pulumi-resource-aws-native/metadata.json")
	require.NoError(t, err)
	var meta metadata.CloudAPIMetadata
	require.NoError(t, json.Unmarshal(data, &meta))

	t.Run("OriginRequestPolicy suppresses reordered headers while keeping real edits", func(t *testing.T) {
		const resourceType = "aws-native:cloudfront:OriginRequestPolicy"
		spec := meta.Resources[resourceType]
		require.Contains(t, spec.UnorderedCollections, "originRequestPolicyConfig/headersConfig/headers")
		require.Contains(t, spec.UnorderedCollections, "originRequestPolicyConfig/cookiesConfig/cookies")
		require.Contains(t, spec.UnorderedCollections, "originRequestPolicyConfig/queryStringsConfig/queryStrings")

		ctrl := gomock.NewController(t)
		ccc := client.NewMockCloudControlClient(ctrl)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p := &cfnProvider{
			name:        "test-provider",
			resourceMap: &meta,
			ccc:         ccc,
			canceler:    &cancellationContext{context: ctx, cancel: cancel},
		}
		urn := resource.NewURN("stack", "project", "", resourceType, "ordering")

		makePolicy := func(headers []any) resource.PropertyMap {
			return resource.NewPropertyMapFromMap(map[string]any{
				"originRequestPolicyConfig": map[string]any{
					"name": "ordering-headers",
					"headersConfig": map[string]any{
						"headerBehavior": "whitelist",
						"headers":        headers,
					},
					"cookiesConfig":      map[string]any{"cookieBehavior": "none"},
					"queryStringsConfig": map[string]any{"queryStringBehavior": "none"},
				},
			})
		}

		desired := makePolicy([]any{
			"Origin",
			"Access-Control-Request-Method",
			"Access-Control-Request-Headers",
			"CloudFront-Viewer-Country",
		})
		awsReordered := makePolicy([]any{
			"Origin",
			"Access-Control-Request-Method",
			"CloudFront-Viewer-Country",
			"Access-Control-Request-Headers",
		})

		cfnLive, err := naming.SdkToCfn(&spec, meta.Types, awsReordered.Mappable())
		require.NoError(t, err)
		ccc.EXPECT().Read(ctx, spec.CfType, "orp-id").Return(cfnLive, true, nil)

		readResp, err := p.Read(ctx, &pulumirpc.ReadRequest{
			Urn:        string(urn),
			Id:         "orp-id",
			Properties: mustMarshalProperties(t, resources.CheckpointPropertyMap(desired, desired)),
		})
		require.NoError(t, err)

		refreshedInputs := mustUnmarshalProperties(t, readResp.Inputs)
		refreshedOutputs := mustUnmarshalProperties(t, readResp.Properties)
		assert.Equal(t, desired, refreshedInputs, "refresh preserves user header order in saved inputs")
		assert.Equal(t, awsReordered["originRequestPolicyConfig"], refreshedOutputs["originRequestPolicyConfig"],
			"outputs retain AWS readback order")

		diffResp, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "orp-id",
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, desired),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, diffResp.Changes)

		// Already-refreshed stack whose checkpointed inputs still store AWS order also heals cleanly.
		legacyDiff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "orp-id",
			Olds: mustMarshalProperties(t, resources.CheckpointPropertyMap(awsReordered, awsReordered)),
			News: mustMarshalProperties(t, desired),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, legacyDiff.Changes)

		// Real header membership changes remain visible.
		edited := makePolicy([]any{
			"Origin",
			"Access-Control-Request-Method",
			"CloudFront-Viewer-Country",
		})
		editDiff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "orp-id",
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, edited),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, editDiff.Changes)
	})

	t.Run("Distribution suppresses reordered methods and aliases, keeps cacheBehaviors ordered", func(t *testing.T) {
		const resourceType = "aws-native:cloudfront:Distribution"
		spec := meta.Resources[resourceType]
		require.Contains(t, spec.UnorderedCollections, "distributionConfig/aliases")
		require.Contains(t, spec.UnorderedCollections, "distributionConfig/defaultCacheBehavior/allowedMethods")
		require.Contains(t, spec.UnorderedCollections, "distributionConfig/defaultCacheBehavior/cachedMethods")
		require.Contains(t, spec.UnorderedCollections, "distributionConfig/cacheBehaviors/*/allowedMethods")
		require.Contains(t, spec.UnorderedCollections, "distributionConfig/cacheBehaviors/*/cachedMethods")
		require.NotContains(t, spec.UnorderedCollections, "distributionConfig/cacheBehaviors")

		ctrl := gomock.NewController(t)
		ccc := client.NewMockCloudControlClient(ctrl)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p := &cfnProvider{
			name:        "test-provider",
			resourceMap: &meta,
			ccc:         ccc,
			canceler:    &cancellationContext{context: ctx, cancel: cancel},
		}
		urn := resource.NewURN("stack", "project", "", resourceType, "dist")

		makeDist := func(aliases, allowed, cached []any, behaviors []any) resource.PropertyMap {
			return resource.NewPropertyMapFromMap(map[string]any{
				"distributionConfig": map[string]any{
					"enabled": true,
					"aliases": aliases,
					"defaultCacheBehavior": map[string]any{
						"targetOriginId":       "origin-a",
						"viewerProtocolPolicy": "redirect-to-https",
						"allowedMethods":       allowed,
						"cachedMethods":        cached,
					},
					"cacheBehaviors": behaviors,
				},
			})
		}

		behaviorAPI := func(allowed, cached []any) map[string]any {
			return map[string]any{
				"pathPattern":          "/api/*",
				"targetOriginId":       "origin-a",
				"viewerProtocolPolicy": "redirect-to-https",
				"allowedMethods":       allowed,
				"cachedMethods":        cached,
			}
		}
		behaviorStatic := map[string]any{
			"pathPattern":          "/static/*",
			"targetOriginId":       "origin-a",
			"viewerProtocolPolicy": "redirect-to-https",
			"allowedMethods":       []any{"GET", "HEAD"},
			"cachedMethods":        []any{"GET", "HEAD"},
		}

		desired := makeDist(
			[]any{"b.example.com", "a.example.com"},
			[]any{"GET", "HEAD", "OPTIONS"},
			[]any{"GET", "HEAD"},
			[]any{behaviorAPI([]any{"GET", "HEAD", "OPTIONS"}, []any{"GET", "HEAD"}), behaviorStatic},
		)
		awsReordered := makeDist(
			[]any{"a.example.com", "b.example.com"},
			[]any{"HEAD", "GET", "OPTIONS"},
			[]any{"HEAD", "GET"},
			[]any{behaviorAPI([]any{"HEAD", "GET", "OPTIONS"}, []any{"HEAD", "GET"}), behaviorStatic},
		)

		cfnLive, err := naming.SdkToCfn(&spec, meta.Types, awsReordered.Mappable())
		require.NoError(t, err)
		ccc.EXPECT().Read(ctx, spec.CfType, "dist-id").Return(cfnLive, true, nil)

		readResp, err := p.Read(ctx, &pulumirpc.ReadRequest{
			Urn:        string(urn),
			Id:         "dist-id",
			Properties: mustMarshalProperties(t, resources.CheckpointPropertyMap(desired, desired)),
		})
		require.NoError(t, err)
		assert.Equal(t, desired, mustUnmarshalProperties(t, readResp.Inputs))

		diffResp, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "dist-id",
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, desired),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, diffResp.Changes)

		// Real membership changes on unordered Distribution collections remain visible.
		editedMethods := makeDist(
			[]any{"b.example.com"},
			[]any{"GET", "HEAD"},
			[]any{"GET", "HEAD"},
			[]any{behaviorAPI([]any{"GET", "HEAD", "OPTIONS"}, []any{"GET", "HEAD"}), behaviorStatic},
		)
		editDiff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "dist-id",
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, editedMethods),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, editDiff.Changes)

		// Swapping cacheBehaviors order changes routing precedence and must still diff.
		swappedBehaviors := makeDist(
			[]any{"b.example.com", "a.example.com"},
			[]any{"GET", "HEAD", "OPTIONS"},
			[]any{"GET", "HEAD"},
			[]any{behaviorStatic, behaviorAPI([]any{"GET", "HEAD", "OPTIONS"}, []any{"GET", "HEAD"})},
		)
		precedenceDiff, err := p.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(urn),
			Id:   "dist-id",
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, swappedBehaviors),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_UNKNOWN, precedenceDiff.Changes)
	})
}

func TestStandardResourceReadReturnsOwnershipFilteredInputs(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name: "test-provider",
		resourceMap: &metadata.CloudAPIMetadata{
			Resources: map[string]metadata.CloudAPIResource{
				"aws:rds/dbInstance:DBInstance": {
					CfType: "AWS::RDS::DBInstance",
					Inputs: map[string]schema.PropertySpec{
						"backupTarget": {TypeSpec: schema.TypeSpec{Type: "string"}},
						"engine":       {TypeSpec: schema.TypeSpec{Type: "string"}},
						"password":     {TypeSpec: schema.TypeSpec{Type: "string"}},
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:                 "object",
								AdditionalProperties: &schema.TypeSpec{Type: "string"},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"backupTarget": {TypeSpec: schema.TypeSpec{Type: "string"}},
						"engine":       {TypeSpec: schema.TypeSpec{Type: "string"}},
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type:                 "object",
								AdditionalProperties: &schema.TypeSpec{Type: "string"},
							},
						},
					},
					TagsProperty: "tags",
					WriteOnly:    []string{"password"},
					CreateOnly:   []string{"password"},
				},
				"aws:logs/logGroup:LogGroup": {
					CfType: "AWS::Logs::LogGroup",
					Inputs: map[string]schema.PropertySpec{
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type: "array",
								Items: &schema.TypeSpec{
									Ref: "#/types/aws-native:index:Tag",
								},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"tags": {
							TypeSpec: schema.TypeSpec{
								Type: "array",
								Items: &schema.TypeSpec{
									Ref: "#/types/aws-native:index:Tag",
								},
							},
						},
					},
					TagsProperty: "tags",
					TagsStyle:    default_tags.TagsStyleKeyValueArray,
				},
				"aws:test:NestedResource": {
					CfType: "AWS::Test::NestedResource",
					Inputs: map[string]schema.PropertySpec{
						nestedConfigProperty: {TypeSpec: schema.TypeSpec{Ref: "#/types/aws-native:test:Config"}},
					},
					Outputs: map[string]schema.PropertySpec{
						nestedConfigProperty: {TypeSpec: schema.TypeSpec{Ref: "#/types/aws-native:test:Config"}},
					},
					UnorderedCollections: []string{"config/items"},
				},
				"aws:iam:Role": {
					CfType: "AWS::IAM::Role",
					Inputs: map[string]schema.PropertySpec{
						"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policies": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:iam:RolePolicy"},
							},
						},
					},
					Outputs: map[string]schema.PropertySpec{
						"assumeRolePolicyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policies": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Ref: "#/types/aws-native:iam:RolePolicy"},
							},
						},
					},
					UnorderedCollections: []string{"policies"},
				},
			},
			Types: map[string]metadata.CloudAPIType{
				"aws-native:index:Tag": {
					Properties: map[string]schema.PropertySpec{
						"key":   {TypeSpec: schema.TypeSpec{Type: "string"}},
						"value": {TypeSpec: schema.TypeSpec{Type: "string"}},
					},
				},
				"aws-native:test:Config": {
					Type: "object",
					Properties: map[string]schema.PropertySpec{
						"mode": {TypeSpec: schema.TypeSpec{Type: "string"}},
						"items": {
							TypeSpec: schema.TypeSpec{
								Type:  "array",
								Items: &schema.TypeSpec{Type: "string"},
							},
						},
					},
				},
				"aws-native:iam:RolePolicy": {
					Type: "object",
					Properties: map[string]schema.PropertySpec{
						"policyDocument": {TypeSpec: schema.TypeSpec{Ref: "pulumi.json#/Any"}},
						"policyName":     {TypeSpec: schema.TypeSpec{Type: "string"}},
					},
				},
			},
		},
		customResources: map[string]resources.CustomResource{},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}
	urn := resource.NewURN("stack", "project", "parent", "aws:rds/dbInstance:DBInstance", "name")

	t.Run("managed drift uses live actual value", func(t *testing.T) {
		oldInputs := resource.PropertyMap{"engine": resource.NewStringProperty("postgres")}
		mockCCC.EXPECT().Read(ctx, "AWS::RDS::DBInstance", "resource-id").Return(
			map[string]interface{}{
				"engine": "mysql",
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(urn),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"engine":   resource.NewStringProperty("postgres"),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "mysql", props["engine"].StringValue())
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.Equal(t, "mysql", inputs["engine"].StringValue())
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		assert.Equal(t, "mysql", checkpoint["engine"].StringValue())
	})

	t.Run("managed optional computed drift uses live actual value", func(t *testing.T) {
		oldInputs := resource.PropertyMap{
			"backupTarget": resource.NewStringProperty("local"),
		}
		mockCCC.EXPECT().Read(ctx, "AWS::RDS::DBInstance", "resource-id").Return(
			map[string]interface{}{
				"backupTarget": "region",
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(urn),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"backupTarget": resource.NewStringProperty("local"),
				"__inputs":     resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "region", props["backupTarget"].StringValue())
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.Equal(t, "region", inputs["backupTarget"].StringValue())
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		assert.Equal(t, "region", checkpoint["backupTarget"].StringValue())
	})

	t.Run("unowned optional computed default stays absent from inputs", func(t *testing.T) {
		oldInputs := resource.PropertyMap{"engine": resource.NewStringProperty("postgres")}
		mockCCC.EXPECT().Read(ctx, "AWS::RDS::DBInstance", "resource-id").Return(
			map[string]interface{}{
				"engine":       "postgres",
				"backupTarget": "region",
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(urn),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"engine":   resource.NewStringProperty("postgres"),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "region", props["backupTarget"].StringValue())
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.False(t, inputs.HasValue("backupTarget"))
		assert.Equal(t, "postgres", inputs["engine"].StringValue())
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		assert.False(t, checkpoint.HasValue("backupTarget"))
		assert.Equal(t, "postgres", checkpoint["engine"].StringValue())
	})

	t.Run("aws managed tag drift is not checkpointed as owned input", func(t *testing.T) {
		oldInputs := resource.PropertyMap{
			"tags": resource.NewObjectProperty(resource.PropertyMap{
				"owner": resource.NewStringProperty("team"),
			}),
		}
		mockCCC.EXPECT().Read(ctx, "AWS::RDS::DBInstance", "resource-id").Return(
			map[string]interface{}{
				"tags": map[string]interface{}{
					"owner":       "team",
					"aws:managed": "external",
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(urn),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"tags":     resource.NewObjectProperty(oldInputs["tags"].ObjectValue()),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		props := mustUnmarshalProperties(t, resp.Properties)
		stateTags := props["tags"].ObjectValue()
		assert.Equal(t, resource.NewStringProperty("external"), stateTags["aws:managed"])

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		inputTags := inputs["tags"].ObjectValue()
		assert.False(t, inputTags.HasValue("aws:managed"))
		checkpointTags := props["__inputs"].SecretValue().Element.ObjectValue()["tags"].ObjectValue()
		assert.False(t, checkpointTags.HasValue("aws:managed"))
	})

	t.Run("key value array tag reorder is not checkpointed as owned input drift", func(t *testing.T) {
		arrayURN := resource.NewURN("stack", "project", "parent", "aws:logs/logGroup:LogGroup", "name")
		oldTags := resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Environment"),
				"value": resource.NewStringProperty("prod"),
			}),
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("Name"),
				"value": resource.NewStringProperty("my-resource"),
			}),
		})
		refreshedTags := []interface{}{
			map[string]interface{}{"key": "Name", "value": "my-resource"},
			map[string]interface{}{"key": "Environment", "value": "prod"},
		}
		oldInputs := resource.PropertyMap{
			"tags": oldTags,
		}
		mockCCC.EXPECT().Read(ctx, "AWS::Logs::LogGroup", "resource-id").Return(
			map[string]interface{}{
				"tags": refreshedTags,
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(arrayURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"tags":     oldTags,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.True(t, oldTags.DeepEquals(inputs["tags"]))
		props := mustUnmarshalProperties(t, resp.Properties)
		checkpointTags := props["__inputs"].SecretValue().Element.ObjectValue()["tags"]
		assert.True(t, oldTags.DeepEquals(checkpointTags))
	})

	t.Run("secret tag value remains secret after refresh", func(t *testing.T) {
		arrayURN := resource.NewURN("stack", "project", "parent", "aws:logs/logGroup:LogGroup", "name")
		oldTags := resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewObjectProperty(resource.PropertyMap{
				"key":   resource.NewStringProperty("secretfoo"),
				"value": resource.MakeSecret(resource.NewStringProperty("secretbar")),
			}),
		})
		oldInputs := resource.PropertyMap{
			"tags": oldTags,
		}
		mockCCC.EXPECT().Read(ctx, "AWS::Logs::LogGroup", "resource-id").Return(
			map[string]interface{}{
				"tags": []interface{}{
					map[string]interface{}{"key": "secretfoo", "value": "secretbar"},
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(arrayURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"tags":     oldTags,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		inputTagValue := inputs["tags"].ArrayValue()[0].ObjectValue()["value"]
		require.True(t, inputTagValue.IsSecret())
		assert.Equal(t, resource.NewStringProperty("secretbar"), inputTagValue.SecretValue().Element)

		props := mustUnmarshalProperties(t, resp.Properties)
		outputTagValue := props["tags"].ArrayValue()[0].ObjectValue()["value"]
		require.True(t, outputTagValue.IsSecret())
		assert.Equal(t, resource.NewStringProperty("secretbar"), outputTagValue.SecretValue().Element)

		checkpointTagValue := props["__inputs"].SecretValue().Element.ObjectValue()["tags"].
			ArrayValue()[0].ObjectValue()["value"]
		require.True(t, checkpointTagValue.IsSecret())
		assert.Equal(t, resource.NewStringProperty("secretbar"), checkpointTagValue.SecretValue().Element)
	})

	t.Run("nested unordered refresh applies sibling drift without adopting live order", func(t *testing.T) {
		nestedURN := resource.NewURN("stack", "project", "parent", "aws:test:NestedResource", "name")
		oldItems := resource.NewArrayProperty([]resource.PropertyValue{
			resource.NewStringProperty("B"), resource.NewStringProperty("A"),
		})
		oldInputs := resource.PropertyMap{
			nestedConfigProperty: resource.NewObjectProperty(resource.PropertyMap{
				"mode": resource.NewStringProperty("old"), "items": oldItems,
			}),
		}
		mockCCC.EXPECT().Read(ctx, "AWS::Test::NestedResource", "resource-id").Return(
			map[string]interface{}{
				"Config": map[string]interface{}{
					"Mode": "new", "Items": []interface{}{"A", "B"},
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(nestedURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				nestedConfigProperty: oldInputs[nestedConfigProperty],
				"__inputs":           resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		inputConfig := inputs[nestedConfigProperty].ObjectValue()
		assert.Equal(t, "new", inputConfig["mode"].StringValue())
		assert.True(t, oldItems.DeepEquals(inputConfig["items"]))

		props := mustUnmarshalProperties(t, resp.Properties)
		outputItems := props[nestedConfigProperty].ObjectValue()["items"].ArrayValue()
		assert.Equal(t, "A", outputItems[0].StringValue())
		checkpointConfig := props["__inputs"].SecretValue().Element.ObjectValue()[nestedConfigProperty].ObjectValue()
		assert.Equal(t, "new", checkpointConfig["mode"].StringValue())
		assert.True(t, oldItems.DeepEquals(checkpointConfig["items"]))
	})

	t.Run("unordered IAM policy refresh preserves desired order", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		oldPolicies := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("B"),
			testRolePolicy("A"),
		})
		oldInputs := resource.PropertyMap{"policies": oldPolicies}
		mockCCC.EXPECT().Read(ctx, "AWS::IAM::Role", "resource-id").Return(
			map[string]interface{}{
				cfnPoliciesPropertyName: []interface{}{
					testRolePolicyRaw("A"),
					testRolePolicyRaw("B"),
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(roleURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"policies": oldPolicies,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.True(t, oldPolicies.DeepEquals(inputs["policies"]))
		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "A", props["policies"].ArrayValue()[0].ObjectValue()["policyName"].StringValue())
		checkpointPolicies := props["__inputs"].SecretValue().Element.ObjectValue()["policies"]
		assert.True(t, oldPolicies.DeepEquals(checkpointPolicies))
	})

	t.Run("unordered IAM policy membership drift is checkpointed", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		oldPolicies := resource.NewArrayProperty([]resource.PropertyValue{
			testRolePolicy("B"),
			testRolePolicy("A"),
		})
		oldInputs := resource.PropertyMap{"policies": oldPolicies}
		mockCCC.EXPECT().Read(ctx, "AWS::IAM::Role", "resource-id").Return(
			map[string]interface{}{
				cfnPoliciesPropertyName: []interface{}{
					testRolePolicyRaw("A"),
					testRolePolicyRaw("C"),
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(roleURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"policies": oldPolicies,
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.Equal(t, "A", inputs["policies"].ArrayValue()[0].ObjectValue()["policyName"].StringValue())
		assert.Equal(t, "C", inputs["policies"].ArrayValue()[1].ObjectValue()["policyName"].StringValue())
		props := mustUnmarshalProperties(t, resp.Properties)
		checkpointPolicies := props["__inputs"].SecretValue().Element.ObjectValue()["policies"]
		assert.True(t, inputs["policies"].DeepEquals(checkpointPolicies))
	})

	t.Run("import adopts live order and later equivalent order has no diff", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		mockCCC.EXPECT().Read(ctx, "AWS::IAM::Role", "resource-id").Return(
			map[string]interface{}{
				cfnPoliciesPropertyName: []interface{}{
					testRolePolicyRaw("A"),
					testRolePolicyRaw("B"),
				},
			}, true, nil,
		)

		readResp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn:        string(roleURN),
			Id:         "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{}),
		})
		require.NoError(t, err)
		importedInputs := mustUnmarshalProperties(t, readResp.Inputs)
		assert.Equal(t, "A", importedInputs["policies"].ArrayValue()[0].ObjectValue()["policyName"].StringValue())

		diffResp, err := provider.Diff(ctx, &pulumirpc.DiffRequest{
			Urn:  string(roleURN),
			Olds: readResp.Properties,
			News: mustMarshalProperties(t, resource.PropertyMap{
				"policies": resource.NewArrayProperty([]resource.PropertyValue{
					testRolePolicy("B"),
					testRolePolicy("A"),
				}),
			}),
		})
		require.NoError(t, err)
		assert.Equal(t, pulumirpc.DiffResponse_DIFF_NONE, diffResp.Changes)
	})

	t.Run("normalized IAM policy document is not checkpointed as owned input drift", func(t *testing.T) {
		roleURN := resource.NewURN("stack", "project", "parent", "aws:iam:Role", "name")
		oldInputs := resource.PropertyMap{
			"assumeRolePolicyDocument": resource.NewStringProperty(`{
				"Version": "2012-10-17",
				"Statement": [{
					"Effect": "Allow",
					"Principal": {"Service": "ec2.amazonaws.com"},
					"Action": "sts:AssumeRole"
				}]
			}`),
			"policies": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"policyName": resource.NewStringProperty("test-policy"),
					"policyDocument": resource.NewObjectProperty(resource.PropertyMap{
						"Version": resource.NewStringProperty("2012-10-17"),
						"Statement": resource.NewArrayProperty([]resource.PropertyValue{
							resource.NewObjectProperty(resource.PropertyMap{
								"Effect":   resource.NewStringProperty("Allow"),
								"Action":   resource.NewStringProperty("*"),
								"Resource": resource.NewStringProperty("*"),
							}),
						}),
					}),
				}),
			}),
		}
		mockCCC.EXPECT().Read(ctx, "AWS::IAM::Role", "resource-id").Return(
			map[string]interface{}{
				"AssumeRolePolicyDocument": map[string]interface{}{
					"Version": "2012-10-17",
					"Statement": []interface{}{
						map[string]interface{}{
							"Effect":    "Allow",
							"Principal": map[string]interface{}{"Service": "ec2.amazonaws.com"},
							"Action":    "sts:AssumeRole",
						},
					},
				},
				cfnPoliciesPropertyName: []interface{}{
					map[string]interface{}{
						"PolicyName": "test-policy",
						"PolicyDocument": map[string]interface{}{
							"Version": "2012-10-17",
							"Statement": []interface{}{
								map[string]interface{}{
									"Effect":   "Allow",
									"Action":   "*",
									"Resource": "*",
								},
							},
						},
					},
				},
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(roleURN),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"assumeRolePolicyDocument": oldInputs["assumeRolePolicyDocument"],
				"policies":                 oldInputs["policies"],
				"__inputs":                 resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.True(t, oldInputs["assumeRolePolicyDocument"].DeepEquals(inputs["assumeRolePolicyDocument"]))
		assert.True(t, oldInputs["policies"].DeepEquals(inputs["policies"]))
		props := mustUnmarshalProperties(t, resp.Properties)
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		assert.True(t, oldInputs["assumeRolePolicyDocument"].DeepEquals(checkpoint["assumeRolePolicyDocument"]))
		assert.True(t, oldInputs["policies"].DeepEquals(checkpoint["policies"]))
	})

	t.Run("create-only write-only value is carried forward through refresh", func(t *testing.T) {
		oldInputs := resource.PropertyMap{
			"engine":   resource.NewStringProperty("postgres"),
			"password": resource.NewStringProperty("secret"),
		}
		mockCCC.EXPECT().Read(ctx, "AWS::RDS::DBInstance", "resource-id").Return(
			map[string]interface{}{
				"engine": "postgres",
			}, true, nil,
		)

		resp, err := provider.Read(ctx, &pulumirpc.ReadRequest{
			Urn: string(urn),
			Id:  "resource-id",
			Properties: mustMarshalProperties(t, resource.PropertyMap{
				"engine":   resource.NewStringProperty("postgres"),
				"password": resource.NewStringProperty("secret"),
				"__inputs": resource.MakeSecret(resource.NewObjectProperty(oldInputs)),
			}),
		})
		require.NoError(t, err)

		props := mustUnmarshalProperties(t, resp.Properties)
		assert.Equal(t, "secret", props["password"].StringValue())
		inputs := mustUnmarshalProperties(t, resp.Inputs)
		assert.Equal(t, "secret", inputs["password"].StringValue())
		checkpoint := props["__inputs"].SecretValue().Element.ObjectValue()
		assert.Equal(t, "secret", checkpoint["password"].StringValue())
	})
}

func TestDelete(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockCCC := client.NewMockCloudControlClient(ctrl)
	mockCustomResource := resources.NewMockCustomResource(ctrl)

	ctx, cancel := context.WithCancel(context.Background())
	provider := &cfnProvider{
		name:            "test-provider",
		resourceMap:     &metadata.CloudAPIMetadata{Resources: map[string]metadata.CloudAPIResource{}},
		customResources: map[string]resources.CustomResource{"custom:resource": mockCustomResource},
		ccc:             mockCCC,
		canceler: &cancellationContext{
			context: ctx,
			cancel:  cancel,
		},
	}

	urn := resource.NewURN("stack", "project", "parent", "custom:resource", "name")
	req := &pulumirpc.DeleteRequest{
		Urn: string(urn),
		Id:  "resource-id",
	}

	t.Run("CustomResource", func(t *testing.T) {
		mockCustomResource.EXPECT().
			Delete(ctx, urn, "resource-id", gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil)

		_, err := provider.Delete(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("CustomResource/Error", func(t *testing.T) {
		mockCustomResource.EXPECT().
			Delete(ctx, urn, "resource-id", gomock.Any(), gomock.Any(), gomock.Any()).
			Return(assert.AnError)

		_, err := provider.Delete(ctx, req)
		assert.Error(t, err)
	})

	t.Run("CustomResource/MalformedState", func(t *testing.T) {
		malformedState, err := structpb.NewStruct(map[string]interface{}{
			"secret": map[string]interface{}{string(resource.SigKey): resource.SecretSig},
		})
		require.NoError(t, err)

		_, err = provider.Delete(ctx, &pulumirpc.DeleteRequest{
			Urn:        string(urn),
			Id:         "resource-id",
			Properties: malformedState,
		})
		require.ErrorContains(t, err, "failed to parse state for delete")
		require.ErrorContains(t, err, "malformed RPC secret")
	})

	t.Run("StandardResource", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Delete(ctx, gomock.Any(), "AWS::S3::Bucket", "resource-id").Return(nil)

		_, err := provider.Delete(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("StandardResource/Error", func(t *testing.T) {
		provider.resourceMap.Resources[classicAWSBucketToken] = metadata.CloudAPIResource{
			CfType: "AWS::S3::Bucket",
		}
		req.Urn = string(resource.NewURN("stack", "project", "parent", classicAWSBucketToken, "name"))

		mockCCC.EXPECT().Delete(ctx, gomock.Any(), "AWS::S3::Bucket", "resource-id").Return(assert.AnError)

		_, err := provider.Delete(ctx, req)
		assert.Error(t, err)
	})

	t.Run("StandardResource/NotFound", func(t *testing.T) {
		req.Urn = string(resource.NewURN("stack", "project", "parent", "unknown:resource", "name"))

		_, err := provider.Delete(ctx, req)
		assert.Error(t, err)
	})
}

func testRolePolicy(name string) resource.PropertyValue {
	return resource.NewObjectProperty(resource.PropertyMap{
		"policyName": resource.NewStringProperty(name),
		"policyDocument": resource.NewObjectProperty(resource.PropertyMap{
			"Version": resource.NewStringProperty("2012-10-17"),
		}),
	})
}

func testRolePolicyRaw(name string) map[string]interface{} {
	return map[string]interface{}{
		"PolicyName": name,
		"PolicyDocument": map[string]interface{}{
			"Version": "2012-10-17",
		},
	}
}

func mustMarshalProperties(t *testing.T, props resource.PropertyMap) *structpb.Struct {
	marshaled, err := plugin.MarshalProperties(props, plugin.MarshalOptions{
		Label:        "test",
		KeepUnknowns: true,
		KeepSecrets:  true,
	})
	if err != nil {
		t.Fatalf("failed to marshal properties: %v", err)
	}
	return marshaled
}

func mustUnmarshalProperties(t *testing.T, props *structpb.Struct) resource.PropertyMap {
	unmarshaled, err := plugin.UnmarshalProperties(props, plugin.MarshalOptions{
		Label:        "test",
		KeepUnknowns: true,
		KeepSecrets:  true,
	})
	if err != nil {
		t.Fatalf("failed to unmarshal properties: %v", err)
	}
	return unmarshaled
}

func jsonPatchEquals(expected []jsonpatch.JsonPatchOperation) gomock.Matcher {
	return jsonPatchMatcher{expected: expected}
}

type jsonPatchMatcher struct {
	expected []jsonpatch.JsonPatchOperation
}

func (m jsonPatchMatcher) Matches(x interface{}) bool {
	actual, ok := x.([]jsonpatch.JsonPatchOperation)
	return ok && reflect.DeepEqual(m.expected, actual)
}

func (m jsonPatchMatcher) String() string {
	return fmt.Sprintf("equals JSON patch %v", m.expected)
}

func parsePluginError(err error) (
	resourceStatus resource.Status, id resource.ID, inputs, props *structpb.Struct, resourceErr error,
) {
	responseErr := rpcerror.Convert(err)

	// If resource was successfully created but failed to initialize, the error will be packed
	// with the live properties of the object.
	resourceErr = responseErr
	for _, detail := range responseErr.Details() {
		if initErr, ok := detail.(*pulumirpc.ErrorResourceInitFailed); ok {
			id = resource.ID(initErr.GetId())
			props = initErr.GetProperties()
			inputs = initErr.GetInputs()
			resourceStatus = resource.StatusPartialFailure
			resourceErr = &plugin.InitError{Reasons: initErr.Reasons}
			break
		}
	}

	return resourceStatus, id, inputs, props, resourceErr
}

func stringPtr(s string) *string {
	return &s
}

func int32Ptr(i int32) *int32 {
	return &i
}
