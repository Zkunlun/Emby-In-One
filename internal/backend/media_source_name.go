package backend

import (
	"fmt"
	"math"
	"strings"
)

func (a *App) serverDisplayName(serverID string) string {
	if a == nil || a.Upstream == nil || serverID == "" {
		return ""
	}
	if client := a.Upstream.ClientByID(serverID); client != nil {
		return client.Name
	}
	return ""
}

func (a *App) formatMediaSourcesDisplayNames(raw any, serverID string) {
	serverName := a.serverDisplayName(serverID)
	for _, source := range mediaSourceMaps(raw) {
		source["Name"] = formatMediaSourceDisplayName(source, serverName)
	}
}

func mediaSourceMaps(raw any) []map[string]any {
	if typed, ok := raw.([]map[string]any); ok {
		return typed
	}
	return asItems(raw)
}

func finitePositive(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v
}

func formatMediaSourceDisplayName(source map[string]any, serverName string) string {
	video := mainMediaSourceVideo(source)
	width := finitePositive(itemNumber(video, "Width"))
	height := finitePositive(itemNumber(video, "Height"))
	if width <= 0 {
		width = finitePositive(itemNumber(source, "Width"))
	}
	if height <= 0 {
		height = finitePositive(itemNumber(source, "Height"))
	}

	parts := make([]string, 0, 3)
	if resolution := mediaSourceResolutionLabel(width, height); resolution != "" {
		parts = append(parts, resolution)
	}
	if video != nil || width > 0 || height > 0 {
		parts = append(parts, mediaSourceDynamicRangeLabel(video))
	}
	if bitrate := mediaSourceBitrateLabel(source, video); bitrate != "" {
		parts = append(parts, bitrate)
	}

	suffix := ""
	if strings.TrimSpace(serverName) != "" {
		suffix = " [" + serverName + "]"
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ") + suffix
	}
	name := strings.TrimSuffix(itemText(source, "Name"), suffix)
	if name == "" {
		name = "Version"
	}
	return name + suffix
}

func mainMediaSourceVideo(source map[string]any) map[string]any {
	var first map[string]any
	for _, stream := range mediaSourceMaps(source["MediaStreams"]) {
		if !strings.EqualFold(itemText(stream, "Type"), "Video") {
			continue
		}
		if isDefault, _ := stream["IsDefault"].(bool); isDefault {
			return stream
		}
		if first == nil {
			first = stream
		}
	}
	return first
}

func mediaSourceResolutionLabel(width, height float64) string {
	switch {
	case width >= 7600 || height >= 4000:
		return "8K"
	case width >= 3800 || height >= 2000:
		return "4K"
	case width >= 2500 || height >= 1400:
		return "1440p"
	case width >= 1900 || height >= 1000:
		return "1080p"
	case width >= 1200 || height >= 700:
		return "720p"
	case width >= 700 || height >= 460:
		return "480p"
	case height > 0:
		return fmt.Sprintf("%.0fp", height)
	default:
		return ""
	}
}

func mediaSourceDynamicRangeLabel(video map[string]any) string {
	ranges := strings.ToLower(strings.Join([]string{
		itemText(video, "ExtendedVideoType"),
		itemText(video, "ExtendedVideoSubType"),
		itemText(video, "VideoRangeType"),
		itemText(video, "VideoRange"),
	}, "\n"))
	transfer := strings.ToLower(strings.TrimSpace(itemText(video, "ColorTransfer")))
	switch {
	case strings.Contains(ranges, "dolbyvision"), strings.Contains(ranges, "dolby vision"), strings.Contains(ranges, "dovi"):
		return "DV"
	case strings.Contains(ranges, "hdr10plus"), strings.Contains(ranges, "hdr10+"), strings.Contains(ranges, "hdr 10+"), strings.Contains(ranges, "hdr 10 plus"):
		return "HDR10+"
	case strings.Contains(ranges, "hlg"), transfer == "arib-std-b67":
		return "HLG"
	case strings.Contains(ranges, "hdr"), transfer == "smpte2084":
		return "HDR"
	default:
		return "SDR"
	}
}

func mediaSourceBitrateLabel(source, video map[string]any) string {
	bps := finitePositive(itemNumber(source, "Bitrate"))
	if bps <= 0 {
		bps = finitePositive(itemNumber(video, "BitRate"))
	}
	if bps <= 0 {
		size := finitePositive(itemNumber(source, "Size"))
		ticks := finitePositive(itemNumber(source, "RunTimeTicks"))
		if size > 0 && ticks > 0 {
			bps = finitePositive(size * 8 * 1e7 / ticks)
		}
	}
	switch {
	case bps >= 1_000_000:
		return fmt.Sprintf("%.1fM", bps/1_000_000)
	case bps >= 1_000:
		return fmt.Sprintf("%dK", int64(math.Round(bps/1_000)))
	default:
		return ""
	}
}
