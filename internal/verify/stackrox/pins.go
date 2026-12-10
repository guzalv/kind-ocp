package stackrox

// The image pins of the consumer proof: one public master-build
// family, digest-pinned. The node-role discovery the proof exists to
// exercise (ROX-7596, Sensor's compliance node-role discovery) ships
// on stackrox master only — merged 2026-11-25 as #24020, with the
// empty-pool skip landed after it (#24396) — and no released chart
// carries it, so the proof points both charts at the public CI build
// of a master commit that descends from both. The two images are one
// family: the same tag names the same commit on both repositories,
// and the charts' compatibility contract requires Central and Sensor
// to move together (a 5.1 sensor against the 5.0.x charts' Central
// is unsupported).
//
// Nature: these are development-feed builds, not releases. The
// digests are the tags' manifest-LIST digests — the family is
// multi-arch (linux/amd64 and linux/arm64 children verified at pin
// time, recorded below) — so every host pulls its own platform
// natively, the same discipline the CO proof's image pins use.
//
// Expiry and removal: re-probe the family when the proof's live gate
// next runs (the tag is per-commit and does not move, but master
// marches on; the pin records one commit's bytes, deliberately).
// Remove the override entirely — and this pin table with it — once a
// released chart's appVersion carries the discovery feature; until
// then the example's own chart pin stays the released 500.0.1 and
// only this proof overrides the images.
const (
	// MainImage is the digest-pinned main image the proof's values
	// overrides point both charts at: Central, Central DB's sibling
	// deployments, Sensor, Admission Control, and the compliance
	// container all run it. Probed 2026-12-09 from the tag below.
	// Manifest-list children at pin time: linux/amd64
	// sha256:e4433ab264b147b6b29a3aa1be905485df86632ff8551d4609ed8e0a5c56f10d,
	// linux/arm64
	// sha256:321e379cc0698b312131d32e1717e80ef8c699c4f7c7e5854745b6d40802a846.
	MainImage = "quay.io/stackrox-io/main@sha256:899a9327e048b0c99c1c6b2b178c424f0308067562a8b181627d3df022ca1bd1"

	// CentralDBImage is the digest-pinned Central DB image the
	// Central values override pins. Same family, same tag, probed
	// 2026-12-09. Manifest-list children at pin time: linux/amd64
	// sha256:c9767c36862ed55f1c878896a8d206e791b30b403e48549e0c9cd380a5618b10,
	// linux/arm64
	// sha256:68b62b4e5279adbf4ad52e04be0e3d0d295105541829a7685ad2b433cd73c2ea.
	CentralDBImage = "quay.io/stackrox-io/central-db@sha256:f732627cc27b344d2c2759d68fdba871f539df9b2b8e06ab77148f3f95e5a9be"

	// FamilyTag is the master-build tag both digests were probed
	// from: the CI build of FamilyCommit, the origin/master head at
	// probe time (2026-12-08), which descends from the discovery
	// merge b583ffe34f (#24020) and the empty-pool skip e1f319af28
	// (#24396).
	FamilyTag = "5.1.x-834-g15d36bd596"

	// FamilyCommit is the commit FamilyTag names, full form, for
	// provenance against the stackrox repository's history.
	FamilyCommit = "15d36bd5961e2502975f8a72906117677fe30826"
)
