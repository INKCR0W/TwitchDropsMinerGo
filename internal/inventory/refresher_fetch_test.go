package inventory

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"twitchdropsminergo/internal/auth"
	"twitchdropsminergo/internal/gql"
)

func TestRefresherRefreshFetchesCampaignDetailsInConcurrentChunks(t *testing.T) {
	t.Parallel()

	now := testNow()
	const batchDuration = time.Second

	client := &fakeGQLClient{
		doFunc: func(_ context.Context, operation gql.Operation) (gql.Response, error) {
			switch operation.OperationName {
			case "Inventory":
				return gql.Response{
					Data: map[string]any{
						"currentUser": map[string]any{
							"inventory": map[string]any{
								"dropCampaignsInProgress": []any{},
								"gameEventDrops":          []any{},
							},
						},
					},
				}, nil
			case "ViewerDropsDashboard":
				campaigns := make([]any, 0, 25)
				for i := range 25 {
					campaigns = append(campaigns, testCampaignMap(testCampaignInput{
						id:       fmt.Sprintf("campaign-%02d", i),
						name:     fmt.Sprintf("Campaign %02d", i),
						status:   "ACTIVE",
						linked:   true,
						startsAt: now.Add(-time.Hour),
						endsAt:   now.Add(time.Duration(i+1) * time.Hour),
						game:     testGameMap(int64(200+i), fmt.Sprintf("Game %02d", i), fmt.Sprintf("game-%02d", i), fmt.Sprintf("https://static.example.com/game-%02d-285x380.jpg", i)),
						drops:    []map[string]any{},
					}))
				}
				return gql.Response{
					Data: map[string]any{
						"currentUser": map[string]any{
							"dropCampaigns": campaigns,
						},
					},
				}, nil
			default:
				return gql.Response{}, fmt.Errorf("收到意外单请求操作: %s", operation.OperationName)
			}
		},
		doBatchFunc: func(_ context.Context, operations []gql.Operation) ([]gql.Response, error) {
			time.Sleep(batchDuration)

			responses := make([]gql.Response, 0, len(operations))
			for _, operation := range operations {
				if got := operation.Variables["channelLogin"]; got != "77" {
					t.Fatalf("channelLogin 变量不匹配: %v", got)
				}
				campaignID := operation.Variables["dropID"].(string)
				responses = append(responses, gql.Response{
					Data: map[string]any{
						"user": map[string]any{
							"dropCampaign": testCampaignMap(testCampaignInput{
								id:       campaignID,
								name:     campaignID,
								status:   "ACTIVE",
								linked:   true,
								startsAt: now.Add(-time.Hour),
								endsAt:   now.Add(2 * time.Hour),
								game:     testGameMap(999, "Game", "game", "https://static.example.com/game-285x380.jpg"),
								drops: []map[string]any{
									testDropMap(testDropInput{
										id:       "drop-" + campaignID,
										name:     "Drop " + campaignID,
										startsAt: now.Add(-time.Hour),
										endsAt:   now.Add(2 * time.Hour),
										required: 15,
										benefits: []map[string]any{
											testBenefitMap("benefit-"+campaignID, "Reward "+campaignID, "DIRECT_ENTITLEMENT"),
										},
									}),
								},
							}),
						},
					},
				})
			}
			return responses, nil
		},
	}

	refresher, err := NewRefresher(Options{
		GQLClient: client,
		AuthState: &fakeAuthState{snapshot: auth.Snapshot{UserID: 77}},
		Clock:     func() time.Time { return now },
		ChunkSize: 20,
	})
	if err != nil {
		t.Fatalf("NewRefresher 返回错误: %v", err)
	}

	var snapshot Snapshot
	var elapsed time.Duration
	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		snapshot, err = refresher.Refresh(t.Context(), RefreshOptions{})
		elapsed = time.Since(startedAt)
	})
	if err != nil {
		t.Fatalf("Refresh 返回错误: %v", err)
	}

	if len(snapshot.Inventory) != 25 {
		t.Fatalf("inventory 数量不匹配: %d", len(snapshot.Inventory))
	}

	batchSizes := append([]int(nil), client.batchSizes...)
	sort.Ints(batchSizes)
	if !slices.Equal(batchSizes, []int{5, 20}) {
		t.Fatalf("CampaignDetails 分块大小不匹配: %#v", batchSizes)
	}
	if elapsed != batchDuration {
		t.Fatalf("CampaignDetails 的分块应并发抓取，每块 %s，实际共用 %s", batchDuration, elapsed)
	}
}
