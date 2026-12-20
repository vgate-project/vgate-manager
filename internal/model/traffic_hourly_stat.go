package model

import "time"

// TrafficHourlyStat stores one per-user-per-node-per-hour traffic delta row,
// written additively by ServerService.ReportTraffic. The (user_id, node_id,
// hour) primary key lets the dashboard series aggregate across all nodes or
// filter down to a single entry point (a real node or one of its virtual
// children). Rows older than 30 days are pruned. empty node_id marks rows
// written before the node dimension existed ("unattributed"); they count
// toward all-node totals but toward no individual node.
type TrafficHourlyStat struct {
	UserID    string    `gorm:"primaryKey;size:36;index"`
	NodeID    string    `gorm:"primaryKey;size:26;index"` // entry point the traffic was booked to ('' = legacy unattributed)
	Hour      time.Time `gorm:"primaryKey;index"`         // hour bucket (UTC, truncated to hour)
	UpTotal   int64     `gorm:"default:0"`                // raw (un-multiplied) up bytes this hour
	DownTotal int64     `gorm:"default:0"`                // raw (un-multiplied) down bytes this hour
	// NULL marks legacy rows where only the last multiplier was recorded.
	UpBilled   *int64
	DownBilled *int64
	Multiplier float64 `gorm:"default:1"`
	CreatedAt  time.Time
}

// TrafficReport is committed in the same transaction as the billed bytes.
type TrafficReport struct {
	NodeID    string    `gorm:"primaryKey;size:26"`
	ReportID  string    `gorm:"primaryKey;size:64"`
	CreatedAt time.Time `gorm:"index"`
}
