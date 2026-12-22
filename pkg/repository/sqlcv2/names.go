package sqlcv2

import "fmt"

// EventSequenceName mirrors the SQL function v2_event_sequence_name.
func EventSequenceName(partitionID int16) string {
	return fmt.Sprintf("v2_event_id_s%d", partitionID)
}
