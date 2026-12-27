package scheduler

import (
	"encoding/json"
	"testing"
)

func TestParseClaimOutcome(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rewards string
		want    claimOutcome
	}{
		"已发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":true,"dropType":{"id":"drop","campaign":{"id":"campaign"}}}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"未关联账号的徽章已发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":false,"dropType":{"id":"drop"}}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"没有返回 dropType": {
			`{"status":"ELIGIBLE_FOR_ALL"}`,
			claimOutcome{claimGranted, "ELIGIBLE_FOR_ALL"},
		},
		"此前已领取": {
			`{"status":"DROP_INSTANCE_ALREADY_CLAIMED"}`,
			claimOutcome{claimGranted, "DROP_INSTANCE_ALREADY_CLAIMED"},
		},
		"未发放": {
			`{"status":"ELIGIBLE_FOR_ALL","isUserAccountConnected":false,"dropType":{"id":"","campaign":{"id":"","detailsURL":""}}}`,
			claimOutcome{claimWithheld, "ELIGIBLE_FOR_ALL"},
		},
		"dropType 为 null": {
			`{"status":"ELIGIBLE_FOR_ALL","dropType":null}`,
			claimOutcome{claimWithheld, "ELIGIBLE_FOR_ALL"},
		},
		"其他 status": {
			`{"status":"INELIGIBLE"}`,
			claimOutcome{claimRejected, "INELIGIBLE"},
		},
		"claimDropRewards 为 null": {
			`null`,
			claimOutcome{claimRejected, ""},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var rewards map[string]any
			if err := json.Unmarshal([]byte(test.rewards), &rewards); err != nil {
				t.Fatalf("解析样本失败: %v", err)
			}
			if got := parseClaimOutcome(rewards); got != test.want {
				t.Fatalf("认领结果不匹配: got=%+v want=%+v", got, test.want)
			}
		})
	}
}
