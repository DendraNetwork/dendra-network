package main

// The staged release of a higher epoch, as kit_update.sh makes and checks it (kit_update.sh::stage_check,
// kit_update.sh::stage_candidate, kit_update.sh::stage_prepare, kit_update.sh::stage_pin,
// kit_update.sh::stage_disk, kit_update.sh::stage_tree_finishes): a clone of the signed tag under
// upgrade-stage/tree, a record stage.env (key=value lines, read by key and never sourced), and the node and
// miner images that tree pins or that were built from it, once the free space where the images land was read
// at or above its floor. It is never applied here: node_upgrade_watch.sh applies it at a halt the chain
// confirms. Every pass verifies it again and removes what no longer holds; this tool also holds the staged
// tag to the threshold of a release (trust.go::minSigners).

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	nodePinRE       = regexp.MustCompile(`^ghcr[.]io/dendranetwork/dendra-node@sha256:[0-9a-f]{64}$`)
	minerPinRE      = regexp.MustCompile(`^ghcr[.]io/dendranetwork/dendra-miner@sha256:[0-9a-f]{64}$`)
	stageBuiltForRE = regexp.MustCompile(`^# built-for: kit_version=([0-9]+) consensus_epoch=([0-9]+) release=(v[0-9]+[.][0-9]+[.][0-9]+)$`)
	imageIDRE       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type stageInfo struct {
	State, Why                                  string // absent | ok | incomplete | removed | failed
	Tag, Commit, Kit, Epoch                     string
	Image, ImageKind, BuiltFor                  string
	Rotation, SignersNew, Key                   string
	Plans                                       plansRead
	TreeWhy                                     string
	MinerImage, MinerKind, MinerWhy             string
	MinerReady                                  bool // the staged miner image is on this host
	Disk, DiskFloor, DiskWhy                    string
	newImage, newImageKind, newImageWhy, staged string
}

func (r *runner) stageRec() string  { return filepath.Join(r.k.stageDir(), "stage.env") }
func (r *runner) stageTree() string { return filepath.Join(r.k.stageDir(), "tree") }

func (r *runner) stageVal(key string) string {
	b, err := os.ReadFile(r.stageRec())
	if err != nil {
		return ""
	}
	p := key + "="
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, p) {
			return strings.ReplaceAll(l[len(p):], "\r", "")
		}
	}
	return ""
}

func dropZeros(s string) string {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	return strconv.FormatInt(n, 10)
}

func (r *runner) stageDrop(why string) {
	r.stg.State, r.stg.Why = "removed", why
	if r.mode == "plan" {
		r.stg.Why = why + " (not removed: --plan)"
		return
	}
	os.RemoveAll(r.k.stageDir())
}

// stageCheck verifies the stage again; what no longer holds is removed.
func (r *runner) stageCheck() {
	r.stg = stageInfo{State: "absent", Plans: plansRead{State: "unreadable"}}
	if _, err := os.Lstat(r.k.stageDir()); err != nil {
		return
	}
	s := &r.stg
	s.Tag, s.Commit = r.stageVal("tag"), r.stageVal("commit")
	s.Kit, s.Epoch = gate(r.stageVal("kit_version")), gate(r.stageVal("consensus_epoch"))
	s.Image, s.ImageKind = r.stageVal("node_image"), r.stageVal("node_image_kind")
	s.Rotation, s.SignersNew = r.stageVal("rotation"), r.stageVal("signers_new")
	s.MinerImage, s.MinerKind, s.MinerWhy = r.stageVal("miner_image"), r.stageVal("miner_image_kind"), r.stageVal("miner_image_why")
	s.Disk, s.DiskFloor, s.DiskWhy = r.stageVal("disk"), gate(r.stageVal("disk_floor_mib")), r.stageVal("disk_why")
	switch s.Disk {
	case "ok", "low", "unmeasured", "":
	default:
		s.Disk, s.DiskWhy = "unmeasured", "its record names a disk answer this file does not read"
	}
	if !releaseTagRE.MatchString(s.Tag) || !hex40RE.MatchString(s.Commit) || s.Kit == "" || s.Epoch == "" {
		r.stageDrop(fmt.Sprintf("its record (%s) is unreadable or incomplete", r.stageRec()))
		return
	}
	switch s.Rotation {
	case "", "addition", "removal":
	default:
		r.stageDrop("its record names a rotation this file does not follow")
		return
	}
	switch {
	case s.ImageKind == "pin":
		if !nodePinRE.MatchString(s.Image) {
			r.stageDrop("its record names a node image that is not a pin of the official namespace")
			return
		}
	case s.ImageKind == "build":
		if !imageIDRE.MatchString(s.Image) {
			r.stageDrop("its record names a built node image that is not an image ID")
			return
		}
	case (s.ImageKind == "none" || s.ImageKind == "") && s.Image == "":
		s.Image = ""
	default:
		r.stageDrop("its record names a node image of an unknown kind")
		return
	}
	switch {
	case s.MinerKind == "pin":
		if !minerPinRE.MatchString(s.MinerImage) {
			r.stageDrop("its record names a miner image that is not a pin of the official namespace")
			return
		}
	case s.MinerKind == "build":
		if !imageIDRE.MatchString(s.MinerImage) {
			r.stageDrop("its record names a built miner image that is not an image ID")
			return
		}
	case (s.MinerKind == "none" || s.MinerKind == "") && s.MinerImage == "":
		s.MinerImage, s.MinerKind = "", "none"
	default:
		r.stageDrop("its record names a miner image of an unknown kind")
		return
	}
	s.BuiltFor = fmt.Sprintf("kit_version=%s consensus_epoch=%s", dropZeros(s.Kit), dropZeros(s.Epoch))
	if ep, err := strconv.ParseInt(s.Epoch, 10, 64); err != nil || ep <= r.epochNow {
		r.stageDrop(fmt.Sprintf("this clone already runs the network rules of %s: nothing is left to apply", s.Tag))
		return
	}
	if r.stageVal("signers_base") != r.sigSHA {
		r.stageDrop(fmt.Sprintf("this clone's docker/RELEASE_SIGNERS is not the file %s was staged with; the next daily run stages it again with the file this kit holds now", s.Tag))
		return
	}
	tree := r.stageTree()
	if gitIn(tree, "rev-parse", "-q", "--verify", "HEAD").text() != s.Commit {
		r.stageDrop(fmt.Sprintf("the staged clone is not on the commit of %s", s.Tag))
		return
	}
	st := gitIn(tree, "status", "--porcelain", "--untracked-files=no")
	if !st.ok() {
		r.stageDrop("the staged clone cannot be read")
		return
	}
	if st.text() != "" {
		r.stageDrop("the staged clone carries changes to tracked files")
		return
	}
	obj, signer, why := r.stagedTagVerified(tree, s.Tag)
	if why != "" {
		r.stageDrop(fmt.Sprintf("the staged tag %s does not verify with this clone's docker/RELEASE_SIGNERS: %s", s.Tag, why))
		return
	}
	s.Key = signer.Fingerprint
	if gitIn(tree, "rev-parse", "-q", "--verify", "refs/tags/"+s.Tag+"^{commit}").text() != s.Commit {
		r.stageDrop(fmt.Sprintf("the staged tag %s names another commit than its record", s.Tag))
		return
	}
	kvb, _ := os.ReadFile(filepath.Join(tree, "docker", "KIT_VERSION"))
	ceb, _ := os.ReadFile(filepath.Join(tree, "docker", "CONSENSUS_EPOCH"))
	if gate(string(kvb)) != s.Kit || gate(string(ceb)) != s.Epoch {
		r.stageDrop("the gates of the staged tree are not those of its record")
		return
	}
	kit, _ := strconv.ParseInt(s.Kit, 10, 64)
	ep, _ := strconv.ParseInt(s.Epoch, 10, 64)
	if r.signers != nil {
		if _, ref := trustOf(obj, s.Tag, s.Commit, kit, ep, r.signers, signer, r.st.revocations()); ref != nil {
			r.stageDrop(fmt.Sprintf("the staged tag %s does not hold under the rules of this tool: %s", s.Tag, ref.Why))
			return
		}
	}
	s.Plans = plansOfTree(tree)
	s.State = "ok"
	if why := stageTreeFinishes(tree); why != "" {
		s.State, s.Why, s.TreeWhy = "incomplete", why, why
		return
	}
	// The miner image does not decide the state: without it the join after the upgrade builds it at the halt,
	// as before (deploy/join.sh::miner_compose_up), and the next pass prepares it again.
	if s.MinerImage != "" && have("docker") {
		if id := runCmd("", nil, time.Minute, "docker", "image", "inspect", "--format", "{{.Id}}", s.MinerImage).text(); imageIDRE.MatchString(id) {
			s.MinerReady = true
		} else {
			s.MinerWhy = fmt.Sprintf("the staged miner image %s is not on this host", s.MinerImage)
		}
	}
	if s.Image == "" {
		s.State, s.Why = "incomplete", fmt.Sprintf("no node image was prepared for %s (%s)", s.Tag, r.stageVal("node_image_why"))
		return
	}
	if !have("docker") {
		s.State, s.Why = "incomplete", "docker is not on this host, so whether the staged node image is here is not known"
		return
	}
	id := runCmd("", nil, time.Minute, "docker", "image", "inspect", "--format", "{{.Id}}", s.Image).text()
	if !imageIDRE.MatchString(id) {
		s.State, s.Why = "incomplete", fmt.Sprintf("the staged node image %s is not on this host", s.Image)
	}
}

// stagedTagVerified: an annotated tag there, an SSH block, a signature of a key the running clone's file
// names (kit_update.sh::stage_tag_verified).
func (r *runner) stagedTagVerified(gitDir, tag string) (*tagObject, *signerKey, string) {
	if gitIn(gitDir, "cat-file", "-t", "refs/tags/"+tag).text() != "tag" {
		return nil, nil, tag + " is not an annotated tag there"
	}
	obj, err := parseTagObject(gitIn(gitDir, "cat-file", "tag", "refs/tags/"+tag).Out)
	if err != nil {
		return nil, nil, err.Error()
	}
	set := r.signers
	if set == nil {
		var perr error
		if set, perr = parseSigners(r.signersRaw); perr != nil {
			return nil, nil, perr.Error()
		}
	}
	k, ref := tagSignature(obj, tag, set)
	if ref != nil {
		return nil, nil, ref.Why
	}
	return obj, k, ""
}

// stageTreeFinishes: the staged tree carries what finishes the upgrade once the clone sits on it.
func stageTreeFinishes(tree string) string {
	if _, err := os.Stat(filepath.Join(tree, "deploy", "testnet-miner", "node_upgrade_watch.sh")); err != nil {
		return "the staged tree carries no deploy/testnet-miner/node_upgrade_watch.sh, which finishes the upgrade once the clone sits on it"
	}
	b, _ := os.ReadFile(filepath.Join(tree, "deploy", "join.sh"))
	if !regexp.MustCompile(`(?m)^[ \t]*--after-upgrade[)]`).Match(b) {
		return "the deploy/join.sh of the staged tree takes no --after-upgrade option, which the join after the upgrade runs with"
	}
	return ""
}

// stagePin is kit_update.sh::stage_pin: (pin, pinned | none | refused, why) for the pin file docker/<name> of
// the staged tree, whose one value line is <key>=<an image of re>, made for that tree's gates. One reader for
// the node and the miner pins, as in deploy/join.sh.
func stagePin(tree, name, key string, re *regexp.Regexp, role string) (string, string, string) {
	f := "docker/" + name
	b, err := os.ReadFile(filepath.Join(tree, "docker", name))
	if err != nil {
		return "", "none", f + " is not in the staged tree"
	}
	text := strings.ReplaceAll(string(b), "\r", "")
	var values []string
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if t := strings.TrimLeft(l, " \t\v\f"); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		values = append(values, l)
	}
	if len(values) == 0 {
		return "", "none", f + " of the staged tree names no image"
	}
	if len(values) != 1 {
		return "", "refused", fmt.Sprintf("%s of the staged tree carries %d value lines where exactly one is expected", f, len(values))
	}
	if !strings.HasPrefix(values[0], key+"=") {
		return "", "refused", fmt.Sprintf("%s of the staged tree is not of the form %s=<reference>", f, key)
	}
	v := strings.TrimPrefix(values[0], key+"=")
	if v == "" {
		return "", "none", f + " of the staged tree names no image"
	}
	if !re.MatchString(v) {
		return "", "refused", fmt.Sprintf("%s of the staged tree names '%s', not an image of the official namespace by full digest", f, v)
	}
	var bf []string
	for _, l := range strings.Split(text, "\n") {
		if stageBuiltForRE.MatchString(l) {
			bf = append(bf, l)
		}
	}
	kvb, _ := os.ReadFile(filepath.Join(tree, "docker", "KIT_VERSION"))
	ceb, _ := os.ReadFile(filepath.Join(tree, "docker", "CONSENSUS_EPOCH"))
	kv, ce := gate(string(kvb)), gate(string(ceb))
	if len(bf) != 1 {
		return "", "refused", fmt.Sprintf("%s of the staged tree pins an image without exactly one '# built-for:' line (%d found)", f, len(bf))
	}
	if kv == "" || ce == "" {
		return "", "refused", "the gates of the staged tree could not be read"
	}
	m := stageBuiltForRE.FindStringSubmatch(bf[0])
	if dropZeros(m[1]) != dropZeros(kv) || dropZeros(m[2]) != dropZeros(ce) {
		return "", "refused", fmt.Sprintf("the %s image pinned by the staged tree was built for kit_version=%s consensus_epoch=%s, and that tree is kit_version=%s consensus_epoch=%s", role, m[1], m[2], kv, ce)
	}
	return v, "pinned", ""
}

// stageNodePin is kit_update.sh::stage_node_pin.
func stageNodePin(tree string) (string, string, string) {
	return stagePin(tree, "NODE_IMAGE", "DENDRA_NODE_IMAGE", nodePinRE, "node")
}

// stageMinerPin is kit_update.sh::stage_miner_pin.
func stageMinerPin(tree string) (string, string, string) {
	return stagePin(tree, "MINER_IMAGE", "DENDRA_MINER_IMAGE", minerPinRE, "miner")
}

// stageDiskFloorDefault is kit_update.sh::STAGE_DISK_FLOOR_DEFAULT, in MiB.
const stageDiskFloorDefault = 10240

// stageDisk is kit_update.sh::stage_disk: (ok | low | unmeasured, why, floor in MiB, the place read, the free MiB
// said and never written). The free space where the images land, read before any image of a stage is pulled or
// built: under WSL the kit's Windows drive, elsewhere the engine's data root
// (docker info), read by df -Pk as the script reads it. A size that could not be read is not a zero that passes.
func (r *runner) stageDisk() (state, why string, floor int, place, free string) {
	v := os.Getenv("DENDRA_STAGE_MIN_FREE_MIB")
	if v == "" {
		v = r.k.val("DENDRA_STAGE_MIN_FREE_MIB")
	}
	floor = boundedInt(v, stageDiskFloorDefault, 1048576)
	wsl, err := runningWSL()
	if err != nil {
		return "unmeasured", err.Error(), floor, "", ""
	}
	if wsl {
		settings, err := loadKitSettings(r.k.env())
		if err != nil {
			return "unmeasured", err.Error(), floor, "", ""
		}
		var legacyDrive string
		if settings.values["DENDRA_NETWORK"] == "testnet" {
			legacyDrive = os.Getenv("DENDRA_WSL_HOST_MOUNT")
		}
		place, err = windowsDrive(settings.values, legacyDrive)
		if err != nil {
			return "unmeasured", err.Error(), floor, place, ""
		}
	} else {
		place, _, _ = strings.Cut(runCmd("", nil, time.Minute, "docker", "info", "--format", "{{.DockerRootDir}}").text(), "\n")
	}
	if place == "" {
		return "unmeasured", "docker info named no data root, so the free space where the images land was not read", floor, place, ""
	}
	kb := ""
	probe := runCmd("", nil, time.Minute, "df", "-Pk", "--", place)
	if ls := strings.Split(probe.text(), "\n"); probe.ok() && len(ls) >= 2 {
		if fs := strings.Fields(ls[1]); len(fs) >= 4 {
			kb = fs[3]
		}
	}
	if kb == "" || strings.Trim(kb, "0123456789") != "" {
		return "unmeasured", fmt.Sprintf("the free space at %s, where the images land, could not be read (df -Pk)", place), floor, place, ""
	}
	if len(kb) > 15 {
		return "unmeasured", fmt.Sprintf("df -Pk answered a free space at %s this file does not read (%s KiB)", place, kb), floor, place, ""
	}
	n, _ := strconv.ParseInt(kb, 10, 64)
	free = strconv.FormatInt(n/1024, 10)
	if n/1024 < int64(floor) {
		return "low", fmt.Sprintf("the free space at %s, where the images land, is below the floor of %d MiB (DENDRA_STAGE_MIN_FREE_MIB)", place, floor), floor, place, free
	}
	return "ok", "", floor, place, free
}

// stagePrepare is kit_update.sh::stage_prepare: for the node or the miner, the pin of the staged tree pulled and
// kept on an engine of its platform, or the image built now from the staged tree, tagged dendra/<role>:upgrade-<tag>
// so that no prune removes it before the halt. One path for both images, so that neither is downloaded nor built
// at the halt.
func (r *runner) stagePrepare(tree, cand, commit, role string) (string, string, string) {
	if !have("docker") {
		return "", "none", "docker is not on this host"
	}
	pinOf := stageNodePin
	if role == "miner" {
		pinOf = stageMinerPin
	}
	pin, state, why := pinOf(tree)
	if state == "pinned" {
		if runCmd("", nil, 2*time.Hour, "docker", "pull", "-q", pin).ok() && runCmd("", nil, time.Minute, "docker", "image", "inspect", pin).ok() {
			img := runCmd("", nil, time.Minute, "docker", "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", pin).text()
			host := runCmd("", nil, time.Minute, "docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").text()
			okPlat := func(p string) bool { return p != "" && !strings.HasPrefix(p, "/") && !strings.HasSuffix(p, "/") }
			if okPlat(img) && img == host {
				return pin, "pin", ""
			}
			r.say(fmt.Sprintf("[updater] the %s image pinned by %s is for %s and this engine runs %s: it is built from the staged tree instead.", role, cand, orWord(okPlat(img), img, "an unread platform"), orWord(okPlat(host), host, "an unread platform")))
		} else {
			r.say(fmt.Sprintf("[updater] the %s image pinned by %s could not be pulled: it is built from the staged tree instead.", role, cand))
		}
	} else {
		r.say(fmt.Sprintf("[updater] %s: the %s image is built from the staged tree.", why, role))
	}
	df := filepath.Join(tree, "docker", "Dockerfile."+role)
	if _, err := os.Stat(df); err != nil {
		return "", "none", fmt.Sprintf("the staged tree pins no usable %s image and carries no docker/Dockerfile.%s", role, role)
	}
	tag := "dendra/" + role + ":upgrade-" + cand
	blog := filepath.Join(r.k.stageDir(), role+"-image-build.log")
	b := runCmd("", nil, 4*time.Hour, "docker", "build", "-f", df, "-t", tag, "--build-arg", "VERSION="+cand, "--build-arg", "COMMIT="+commit, tree)
	os.WriteFile(blog, append(b.Out, b.Err...), 0o644)
	if !b.ok() {
		r.say(fmt.Sprintf("[updater] the build of the %s image failed; the end of its output:", role))
		ls := strings.Split(strings.TrimRight(string(append(b.Out, b.Err...)), "\n"), "\n")
		if len(ls) > 5 {
			ls = ls[len(ls)-5:]
		}
		for _, l := range ls {
			r.say("    " + l)
		}
		return "", "none", fmt.Sprintf("the %s image could not be built from the staged tree (the end of %s says why)", role, blog)
	}
	id := runCmd("", nil, time.Minute, "docker", "image", "inspect", "--format", "{{.Id}}", tag).text()
	if !imageIDRE.MatchString(id) {
		return "", "none", fmt.Sprintf("the ID of the %s image built from the staged tree could not be read", role)
	}
	return id, "build", ""
}

// stageImage is kit_update.sh::stage_image: the node image.
func (r *runner) stageImage(tree, cand, commit string) (string, string, string) {
	return r.stagePrepare(tree, cand, commit, "node")
}

// stageMinerImage is kit_update.sh::stage_miner_image: the miner image, for a kit whose recorded join runs a
// miner (deploy/join.sh: the last of --miner and --validator, miner without either).
func (r *runner) stageMinerImage(tree, cand, commit string) (string, string, string) {
	if r.role() != "miner" {
		return "", "none", "the recorded join runs a validator, which runs no miner"
	}
	return r.stagePrepare(tree, cand, commit, "miner")
}

// role is the recorded join's role, miner when no re-run was read.
func (r *runner) role() string {
	if r.rr == nil || r.rr.Role == "" {
		return "miner"
	}
	return r.rr.Role
}

func orWord(ok bool, a, b string) string {
	if ok {
		return a
	}
	return b
}

func (r *runner) stageSay() {
	s := &r.stg
	switch s.State {
	case "removed":
		r.say("[updater] the staged release was removed: " + s.Why)
		return
	case "ok", "incomplete":
	default:
		return
	}
	r.say(fmt.Sprintf("[updater] staged: %s (%s), in %s; tag verified with this clone's docker/RELEASE_SIGNERS (key %s)", s.Tag, s.Commit, r.k.stageDir(), orQ(s.Key)))
	if s.Plans.State == "read" {
		r.say(fmt.Sprintf("  plans      %s (chain/app/upgrades.go::upgradePlans of the staged tree)", s.Plans.Plans))
	} else {
		r.say(fmt.Sprintf("  plans      none read (%s): node_upgrade_watch.sh acts on no halt for this stage, and the operator moves the kit by hand", s.Plans.Why))
	}
	if s.TreeWhy != "" {
		r.say(fmt.Sprintf("  not acted on: %s. node_upgrade_watch.sh does not act on this stage, and no node image is prepared for it; the release has to be cut again from a tree that carries both", s.TreeWhy))
		return
	}
	switch s.State + ":" + s.ImageKind {
	case "ok:pin":
		r.say(fmt.Sprintf("  node image %s (pinned by docker/NODE_IMAGE of the staged tree, pulled)", s.Image))
	case "ok:build":
		r.say(fmt.Sprintf("  node image %s (built from the staged tree, tagged dendra/node:upgrade-%s)", s.Image, s.Tag))
	default:
		r.say(fmt.Sprintf("  node image not prepared: %s. node_upgrade_watch.sh does not act on a stage without it; the next pass prepares it again", s.Why))
	}
	switch {
	case s.MinerReady && s.MinerKind == "pin":
		r.say(fmt.Sprintf("  miner image %s (pinned by docker/MINER_IMAGE of the staged tree, pulled)", s.MinerImage))
	case s.MinerReady && s.MinerKind == "build":
		r.say(fmt.Sprintf("  miner image %s (built from the staged tree, tagged dendra/miner:upgrade-%s)", s.MinerImage, s.Tag))
	case strings.Contains(s.MinerWhy, "runs a validator"):
		r.say("  miner image none: " + s.MinerWhy)
	default:
		r.say(fmt.Sprintf("  miner image not prepared (%s): the join after the upgrade pulls or builds it at the halt, as before; the next pass prepares it again", orWord(s.MinerWhy != "", s.MinerWhy, "no reason recorded")))
	}
	switch s.Disk {
	case "ok":
		r.say(fmt.Sprintf("  disk       at or above the floor of %s MiB where the images land, when they were prepared", orQ(s.DiskFloor)))
	case "low", "unmeasured":
		r.say(fmt.Sprintf("  disk       %s: %s. Nothing was pulled or built; free some space, and the next pass prepares the images again", s.Disk, s.DiskWhy))
	}
	r.say(fmt.Sprintf("  at the halt of one of these plans, node_upgrade_watch.sh moves the clone to %s, starts the node on that image and replays the recorded join with --after-upgrade <plan>", s.Tag))
}

// stagedImages is what stageCandidate prepared, written to the record: the node and miner images and the answer of
// the disk floor (never the free space itself, which changes from one run to the next).
type stagedImages struct {
	Img, Kind, Why, MImg, MKind, MWhy, Disk, DiskWhy string
	Floor                                            int
}

func (r *runner) stageWrite(c *candidate, plans string, im stagedImages) error {
	floor := ""
	if im.Disk != "" {
		floor = strconv.Itoa(im.Floor)
	}
	lines := [][2]string{
		{"tag", c.Tag}, {"commit", c.Commit}, {"kit_version", strconv.FormatInt(c.Kit, 10)},
		{"consensus_epoch", strconv.FormatInt(c.Epoch, 10)}, {"source_commit", c.VSrc}, {"signing_key", c.VKey},
		{"signers_base", r.sigSHA}, {"signers_new", c.Rot.NewSHA}, {"rotation", c.Rot.Kind}, {"plans", plans},
		{"node_image", im.Img}, {"node_image_kind", im.Kind}, {"node_image_why", im.Why},
		{"miner_image", im.MImg}, {"miner_image_kind", im.MKind}, {"miner_image_why", im.MWhy},
		{"disk", im.Disk}, {"disk_floor_mib", floor}, {"disk_why", im.DiskWhy},
		{"staged_at", r.now().UTC().Format("2006-01-02T15:04:05Z")},
	}
	var b strings.Builder
	for _, kv := range lines {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
	}
	tmp := r.stageRec() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.stageRec())
}

// stageCandidate is kit_update.sh::stage_candidate: c passed every bound and carries a higher epoch.
func (r *runner) stageCandidate(c *candidate) bool {
	dir := r.k.stageDir()
	s := r.stg
	keep, nodeKept := false, false
	if s.State == "ok" && s.Tag == c.Tag && s.Commit == c.Commit {
		if r.role() != "miner" || s.MinerReady {
			r.say(fmt.Sprintf("[updater] %s is staged already, and verified again by this run.", c.Tag))
			r.stageSay()
			return true
		}
		// The node image is there and the miner image is not: only the miner image is prepared again.
		keep, nodeKept = true, true
		r.say(fmt.Sprintf("[updater] %s is staged without its miner image (%s): the miner image is prepared again.", c.Tag, orWord(s.MinerWhy != "", s.MinerWhy, "none was prepared")))
	} else if s.State == "incomplete" && s.Tag == c.Tag && s.Commit == c.Commit {
		keep = true
		r.say(fmt.Sprintf("[updater] %s is staged without its node image (%s): the image is prepared again.", c.Tag, s.Why))
	} else if s.State == "ok" || s.State == "incomplete" {
		r.say(fmt.Sprintf("[updater] the stage of %s is replaced by %s, the release of the lowest epoch above this clone's, the one whose plan halts the chain first.", s.Tag, c.Tag))
		os.RemoveAll(dir)
	}
	fail := func(why string) bool {
		os.RemoveAll(dir)
		r.stg.State, r.stg.Why = "failed", why
		return false
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		r.stg.State, r.stg.Why = "failed", dir+" could not be made"
		return false
	}
	tree, nw := r.stageTree(), filepath.Join(dir, "tree.new")
	if !keep {
		os.RemoveAll(nw)
		os.RemoveAll(tree)
		ok := runCmd("", nil, 10*time.Minute, "git", "-c", "init.defaultBranch=stage", "init", "-q", nw).ok() &&
			gitIn(nw, "fetch", "-q", "--no-tags", r.k.Repo, "refs/tags/"+c.Tag+":refs/tags/"+c.Tag).ok() &&
			gitIn(nw, "-c", "advice.detachedHead=false", "checkout", "-q", "--detach", "refs/tags/"+c.Tag).ok()
		if !ok {
			return fail(fmt.Sprintf("the clone of %s under %s could not be made (git init, a fetch from this clone, a checkout)", c.Tag, dir))
		}
		_, _, why := r.stagedTagVerified(nw, c.Tag)
		if gitIn(nw, "rev-parse", "-q", "--verify", "HEAD").text() != c.Commit || why != "" {
			if why == "" {
				why = "another commit"
			}
			return fail(fmt.Sprintf("the staged clone of %s does not hold the tag this run verified (%s)", c.Tag, why))
		}
		if os.Rename(nw, tree) != nil {
			return fail("the staged clone could not be put in place")
		}
	}
	pr := plansOfTree(tree)
	im := stagedImages{Kind: "none", MKind: "none"}
	// Nothing is pulled or built for a tree that cannot finish the upgrade, nor below the floor of free space where
	// the images land, nor on a size that was not read (kit_update.sh::stage_candidate).
	if why := stageTreeFinishes(tree); why == "" {
		var place, free string
		im.Disk, im.DiskWhy, im.Floor, place, free = r.stageDisk()
		if nodeKept {
			im.Img, im.Kind = s.Image, s.ImageKind
		}
		switch im.Disk {
		case "ok":
			r.say(fmt.Sprintf("[updater] free space at %s: %s MiB, at or above the floor of %d MiB (DENDRA_STAGE_MIN_FREE_MIB): the images of %s are prepared now, not at the halt.", place, free, im.Floor, c.Tag))
			if !nodeKept {
				im.Img, im.Kind, im.Why = r.stageImage(tree, c.Tag, c.Commit)
			}
			im.MImg, im.MKind, im.MWhy = r.stageMinerImage(tree, c.Tag, c.Commit)
		default:
			if im.Disk == "low" {
				r.say(fmt.Sprintf("[updater] %s: %s MiB free. Nothing is pulled or built for %s; free some space, and the next pass prepares its images again.", im.DiskWhy, free, c.Tag))
			} else {
				r.say(fmt.Sprintf("[updater] not measured: %s. Nothing is pulled or built for %s on an unread floor; the next pass reads it again.", im.DiskWhy, c.Tag))
			}
			if !nodeKept {
				im.Why = im.DiskWhy
			}
			if r.role() == "miner" {
				im.MWhy = im.DiskWhy
			} else {
				im.MImg, im.MKind, im.MWhy = r.stageMinerImage(tree, c.Tag, c.Commit)
			}
		}
	} else {
		im.Why, im.MWhy = why, why
	}
	if r.stageWrite(c, pr.Plans, im) != nil {
		return fail(fmt.Sprintf("the record %s could not be written", r.stageRec()))
	}
	r.stageCheck()
	r.stageSay()
	return r.stg.State == "ok" || r.stg.State == "incomplete"
}

// stageRetryWait is how long a stage that failed fails times in a row waits for its next try: 1 h, then twice
// as long each time, up to 24 h (suite s3, C10). Before, a failed stage, or one without its node image, was
// tried again at every pass, a pull of up to 2 h and a build of up to 4 h each time.
func stageRetryWait(fails int) time.Duration {
	w := time.Hour
	for i := 1; i < fails && w < 24*time.Hour; i++ {
		w *= 2
	}
	return min(w, 24*time.Hour)
}

// stageRelease stages a release of a higher epoch once its delay has passed: never applied here.
func (r *runner) stageRelease(c *candidate) *outcome {
	if r.mode == "plan" {
		return r.done("plan", fmt.Sprintf("--plan: %s (a release that changes the network rules) passes every bound and would be staged in %s, never applied: node_upgrade_watch.sh applies it at the halt of one of its plans. Nothing moved.", c.Tag, r.k.stageDir()))
	}
	rd, _ := r.readinessOf(c)
	r.doc.StagedNext = &candidateDoc{Tag: c.Tag, Signatures: c.Trust.Keys, ApplyAt: rd.At.UTC(), BlocksLeft: rd.BlocksLeft}
	t := r.st.StageTry
	if t != nil && (t.Tag != c.Tag || t.Commit != c.Commit) {
		t, r.st.StageTry = nil, nil
	}
	var said string
	switch {
	case !rd.Ready:
		said = fmt.Sprintf("It is staged on this machine from %s UTC, after its delay", rd.At.UTC().Format("2006-01-02 15:04"))
	case t != nil && r.now().Before(t.Last.Add(stageRetryWait(t.Fails))):
		next := t.Last.Add(stageRetryWait(t.Fails)).UTC().Format("2006-01-02 15:04")
		r.say(fmt.Sprintf("[updater] the stage of %s failed %d time(s) in a row (%s): the next try is at %s UTC.", c.Tag, t.Fails, t.Why, next))
		said = fmt.Sprintf("It could not be staged whole (%s); the next try is at %s UTC", t.Why, next)
	default:
		staged := r.stageCandidate(c)
		// A stage whose node image is there and whose miner image is not (a miner's kit) is not whole either: its miner
		// image waits for the same delay as a node image would, never a pull or a build at every hourly pass.
		minerMissing := r.stg.State == "ok" && r.role() == "miner" && !r.stg.MinerReady
		if r.stg.State == "ok" && !minerMissing {
			r.st.StageTry = nil
			said = "It is staged, not applied (above)"
			break
		}
		why := r.stg.Why
		if minerMissing {
			why = "the miner image: " + orWord(r.stg.MinerWhy != "", r.stg.MinerWhy, "none was prepared")
		}
		fails := 1
		if t != nil {
			fails = t.Fails + 1
		}
		r.st.StageTry = &stageTry{Tag: c.Tag, Commit: c.Commit, Fails: fails, Why: why, Last: r.now().UTC()}
		next := r.st.StageTry.Last.Add(stageRetryWait(fails)).Format("2006-01-02 15:04")
		r.say(fmt.Sprintf("[updater] the stage of %s is not whole (%s): the next try is at %s UTC.", c.Tag, why, next))
		if minerMissing {
			said = fmt.Sprintf("It is staged, not applied (above), without its miner image, which is built at the halt if it is still missing; the next try is at %s UTC", next)
		} else if staged {
			said = fmt.Sprintf("It is staged, not applied (above), without its node image; the next try is at %s UTC", next)
		} else {
			said = fmt.Sprintf("It could not be staged (%s); the next try is at %s UTC", r.stg.Why, next)
		}
	}
	return r.refuse("staged-epoch", fmt.Sprintf("%s changes the network rules this clone runs: that is a new node binary and a governed upgrade, never an automatic act. %s; read the announcement of %s.", c.Tag, said, c.Tag))
}

// stageCheckMode is kit_update.sh --stage-check: the stage verified again, answered as key=value lines.
// The lines are those of the script, key for key, so that node_upgrade_watch.sh can read either.
func (r *runner) stageCheckMode() int {
	w := r.stdout
	if _, err := os.Stat(r.k.env()); err != nil {
		fmt.Fprintf(w, "[kit-update] refused: no kit here (%s): nothing to update.\n[kit-update] nothing moved.\n", r.k.env())
		return codeRefused
	}
	if !have("git") {
		fmt.Fprintf(w, "stage=unmeasured\nwhy=git is not installed\n")
		return codeUnmeasured
	}
	if !gitIn(r.k.Repo, "rev-parse", "--git-dir").ok() {
		fmt.Fprintf(w, "stage=unmeasured\nwhy=%s is not a git clone\n", r.k.Repo)
		return codeUnmeasured
	}
	ceb, _ := os.ReadFile(filepath.Join(r.k.Repo, "docker", "CONSENSUS_EPOCH"))
	ce := gate(string(ceb))
	sha, raw, err := fileSHA(filepath.Join(r.k.Repo, "docker", "RELEASE_SIGNERS"))
	ep, perr := strconv.ParseInt(ce, 10, 64)
	if ce == "" || err != nil || perr != nil {
		fmt.Fprintf(w, "stage=unmeasured\nwhy=this clone has no readable docker/CONSENSUS_EPOCH or docker/RELEASE_SIGNERS\n")
		return codeUnmeasured
	}
	r.epochNow, r.sigSHA, r.signersRaw = ep, sha, raw
	if rec := r.k.val("DENDRA_RELEASE_SIGNERS_SHA256"); rec != "" && rec != sha {
		fmt.Fprintf(w, "stage=unmeasured\nwhy=docker/RELEASE_SIGNERS of this clone is not the file this kit recorded, and nothing is verified with it\n")
		return codeUnmeasured
	}
	if set, err := parseSigners(raw); err == nil {
		r.signers = set
	}
	r.stageCheck()
	s := r.stg
	fmt.Fprintf(w, "stage=%s\nwhy=%s\n", s.State, s.Why)
	for _, kv := range [][2]string{
		{"tag", s.Tag}, {"commit", s.Commit}, {"kit_version", s.Kit}, {"consensus_epoch", s.Epoch},
		{"plans", s.Plans.Plans}, {"plans_state", s.Plans.State}, {"plans_why", s.Plans.Why},
		{"node_image", s.Image}, {"node_image_kind", s.ImageKind}, {"node_image_built_for", s.BuiltFor},
		{"rotation", s.Rotation}, {"signers_new", s.SignersNew}, {"signing_key", s.Key},
		{"miner_image", s.MinerImage}, {"miner_image_kind", s.MinerKind}, {"miner_image_ready", orWord(s.MinerReady, "1", "0")},
		{"miner_image_why", s.MinerWhy}, {"disk", s.Disk}, {"disk_floor_mib", s.DiskFloor}, {"disk_why", s.DiskWhy},
	} {
		fmt.Fprintf(w, "%s=%s\n", kv[0], kv[1])
	}
	if s.State == "ok" {
		return codeOK
	}
	return codeRefused
}
