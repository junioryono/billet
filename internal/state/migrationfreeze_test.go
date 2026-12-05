package state

import "testing"

// EVERY MIGRATION THAT HAS SHIPPED IS FROZEN, AND THIS IS WHAT ENFORCES IT.
//
// A migration is identified by its version AND a checksum of its statement
// bytes, so `Open` refuses a ledger whose recorded checksum does not match the
// binary's — which is correct, and is also a control plane that will not start.
// The comment above `migrations` has always said "never edit or reorder an
// existing entry", and TestMigrationVersionsAreUniqueAndAscending has always
// held the versions to it. Nothing pinned the published statement BYTES or
// names, which is the half the rule was broken by — with a comment.
//
// MEASURED, NOT IMAGINED: two explanatory lines were added inside migration 1's
// CREATE TABLE (ef84c7b). The SQL was unchanged in every sense that matters to
// SQLite, the checksum covers the bytes, and every ledger written before that
// commit stopped opening — found on the reference host, whose control plane
// answered `migration 1 (nodes) was applied with different SQL than this binary
// contains` against a database that was perfectly fine.
//
// So the sums below are a record of what has been PUBLISHED. Adding a migration
// adds a line. Changing one — including its comments, its whitespace, or the
// order of its statements — fails here, in CI, instead of on somebody's host
// during an upgrade. If a line here has to change, the honest answer is almost
// always a new migration instead.
var migrationsAreFrozen = map[int]struct{ Name, Sum string }{
	1:   {"nodes", "f9d182cd09112bc4f227734f90c06cd58a20a1e17f39e9f331a9d578b75d4574"},
	2:   {"leases", "bd7c37ee04238d657a1ca665056558f13317324e29c9202a3f5dd9148e6dd462"},
	3:   {"cache_generations", "68ab2303fcc7ba622e28d83326b0d2605c63bc67a01596857760eb3bfecd2a5f"},
	4:   {"job_history", "90d528a1b8ae213716a25400f97c6c63709b21a48aa24928fb67b786bc918342"},
	5:   {"lease_placement", "d430770febaf8ee0622021661900265570a2a93e846a54683018b0e6b7f69232"},
	6:   {"lease_guest_os", "ae14256fd1e9210c1d7c9409e311b28d5f053dac7cd7b3591a438144553785da"},
	7:   {"lease_placement_facts", "3fd6dfdee48ad59f57760f92ef8f61ff5401368fc74675fc7bc434db2ab8581f"},
	8:   {"lease_request_id", "5d9c22fdde6854edee677778f4c43b4ce9381585ba50df3d541eaf200b28d705"},
	9:   {"lease_provider_list", "e96a600a0ff93e12eb70f7ea4fd9979055925f0753d880cfef00698f16e8b03c"},
	10:  {"node_site", "6d3e13494557b06aaef45a8f4e57129572e0935b43cf7905e6652fb40406a002"},
	11:  {"node_liveness", "de371098d2af92070a9c23d4ead2b17fec46eb4e32f6e34f1196d04488e7f549"},
	12:  {"cert_revocation", "89d003db6ab76cac213b9b372b851defffacfb4dcd81c0aa9de30382ede465fa"},
	13:  {"node_enrollment", "797a9c4fa4a7140532d2b4b34e57e94330bbda58d1163c758b6d39107cedefd5"},
	14:  {"join_tokens", "98baec445039e41b32cc19356c4327825742d0a6e04309377136ecdbfc4dc2d7"},
	15:  {"issued_certs", "23ace08a8728a2e95e3b2ddc9485f616ebe53b877d830c4c31a3587eb1eb9140"},
	16:  {"lease_quarantine", "20c12e51239b57b26501f8839d67c087e3f8c1e2f44d5120e401be7e506f3a0f"},
	17:  {"strict_trust_tables", "f34b17abd11cb38b09d40a427d9bf4134b4dfaf73bfd5dc3ba1a90f476c3c933"},
	18:  {"node_revocations", "52f2deabc38503c15d5b8bdb274264f8a77f318e6ead5db0f5068906d6fd4cec"},
	19:  {"ec2_shape_accounting", "3961b589433bb94f3de33eb277feaa34f4bca3377276485d5242022ad8c266f3"},
	20:  {"custody_visibility", "23f2056d3c6745c9c0ead46b4063a229f4f73e7e36fbc97c46842b31f4d0115b"},
	21:  {"lease_failure_reason", "f686693c9c850b6f0dbe4c3e67464f25091411789b5369f8172034e173fd888b"},
	22:  {"pending_completions", "46f19127d14300947d7919f8e0963c1ce27f3ead8b09d6382193e5093dfe86e6"},
	23:  {"pending_completion_lease", "34ce52002356ffdd578ff4bfac98a11d9f12ba9a67ae0434ee80f91a12b896fa"},
	24:  {"pending_completion_recovery", "ab201b57594f9c8ec76ff52e19715cc2995533b6909cacfc5a96979ff64f0da7"},
	25:  {"pending_completion_acknowledgement", "a0122cd1a20d08d02658016a0ea9125293819507c8db9a0d50d471233a2622c0"},
	26:  {"direct_assignment_identity", "7af5dcfbe806adb5a50977c887469e0ab6be23304226cb6c2bed1a5bc56e771d"},
	27:  {"cache_interception_policy", "38568fe9216942e132d4a8948dc30fca8c3d796c4855f67ae3295be47132d9e2"},
	28:  {"pool_runner_identity", "f5c2ec58cc95d0500ea82755a087da87f467918cd013c0e9cc876ac160eb21a0"},
	29:  {"pool_slot_identity", "9a59af9c6a83c7ee192f66f112643c81f7bc1f02d1027d4f861063185159376c"},
	30:  {"lease_deregistered", "77da2a9ceca081ab4050df37f0f67dd575497951713167faf948cf3a8a1fb75b"},
	31:  {"admission", "485e0f54c823ed0c214b6174a3399a62e4bf0ea116af6cdfbd0f050ee12b94a7"},
	32:  {"scale_set_provenance", "f1b86d399cb1761827b5be88bff263c879b8b1dd8dae823103dfc95f831776f7"},
	33:  {"node_inventory", "a32b7718fd0f0f049c9119cebad2c0811519243c6bf5ca77ac3b4e717a91fe15"},
	34:  {"node_wire_version", "8dd67c4a993b11f89eefcf74a1d3824170982261d1be087db8871a781c73c526"},
	35:  {"job_disruption", "f82ec7afdd692de7af6b4b5bb340c32234868dd6bc15fea241cd3861e1b6753d"},
	36:  {"pending_completion_lease_index", "be83cb5000ea62791f1314712fd45ae246b4590aa64c5d8369aded989c4d24a9"},
	37:  {"compute_barrier", "1059e72328766af681320952a213b33f9f83f14f0b24fac69287894f44e3f94d"},
	38:  {"force_destroy", "dfc24b73449c7ee9a7ffc0f19b06aa7f96161bb051b565bc75422beb3d090606"},
	39:  {"rollout", "b1a1fe04bf45aed9cb99aa4963d7cf7eeca7fd772196db3339a731831c518aa7"},
	40:  {"rollout_dispatch_epoch", "5f334ba2e0958e1fb6f4abe98b66379c7c528a3182266b913ceef10d75cd7422"},
	41:  {"node_digest", "1b407c588dd60af3f6826848e4e309556482a6cdaa4a90c22353dad8331bc8d1"},
	42:  {"rollout_converged_digest", "3bda4e22bad2e03e3c82802aca4953bfde6515abdec9c831b098b7ec0f12722a"},
	43:  {"codebuild_fleet", "f56a928944bb47b3e43fc44fc7df0d2b8ec4161ae12a96c423da35704676e8bb"},
	44:  {"controller_claim", "b5135c0c1c32f4ecf3965dd46741828de3ab2bad0763bb4f368c615fbfae5c40"},
	45:  {"deployment_binding", "6cc49c0a2bbccb9cba02100a6e06c9a770edd371a9e87d5b3596c1410ba68988"},
	46:  {"codebuild_registration_sweep", "e4c2039a1bb13c3dfd589b6be5642a76858882c8a101b67a83a7312d99f651f6"},
	47:  {"lease_holder_incarnation", "4f95b57519565556debad4d0b41c87edf48f79af13db7ba6de4fbe5802f1d3a0"},
	48:  {"release_watermark", "edaad1bef5b7708f999548cce3e2530c994f80a6a90b5dcce30372b3f1d9f5bf"},
	49:  {"job_placement_and_cache", "a052f6862ee853fe159856eebe37fc1041a56983c50eccb881897994b6df0538"},
	50:  {"rollout_last_refusal", "d06df6f7e942f3776a59a0017170fb4625e6799858fb62a923e92ba1b2a79438"},
	51:  {"controller_retirement", "5f60d8dbeb975dd8efb04705450c90f9093851c99cf9d7cd1e86df7f02176519"},
	52:  {"listener_capacity", "9891207697e568e93ac216577e032db5883373ce07cfb547959bf4b952eff1ec"},
	53:  {"job_cache_identity", "c9ef521c804ebd6b7499f4e6551e42af759a62502d035df7e685d229e80e4336"},
	54:  {"cache_blocks_by_kind", "3570513b691999e53b168a0f4336f80432ba2ebb25819893b90f9a464fb697e5"},
	55:  {"build_cache_observations", "a119ad09c213d06dfedb2be431186969733a6ffe416c8c1fa020d5abdf6831a1"},
	56:  {"job_identity", "5a9ac2a0f76cb7437b83288eae7b10156c85cf6113fd1d013db43bb89d6b9cab"},
	57:  {"job_usage", "625a06e880841cfbb0c780452c5d6657d5c2dd974111194c26031fd204d8487c"},
	58:  {"job_counters", "315e16674006718953b13640016c7c1d6bed10066a6dd5becd9c4e90f1f39f24"},
	59:  {"job_destinations", "e1a2e3a0ee4964257824de426bd03ffb4f9040f6696818f151931a965daf76b2"},
	60:  {"job_guest_reports", "2a682e436b21d54b946fc0ea74a0c1dc982c1fc5969e90dc809896f433969c49"},
	61:  {"job_queue_times", "78751ecbf92aea8ae51146316a0bb54b12bc233536c76ed016bf763545f17126"},
	62:  {"job_github_run", "2080cdd0d14270fdef6e3ba16ce2f6468a21504a6e0be6105c90937f58c452db"},
	63:  {"job_detail_retention", "5e3211ca92e87a84d63efb8b8239e591212d593216652e9a5311eb3a36a17714"},
	64:  {"runner_github_target", "ad44e3450d0c2386e01797eca2f1a56eb46bb806a68ff2ec37e3e0a50dc991ad"},
	65:  {"job_phase_times", "ab61a26bc3b9acdd9c5e4d7f4b5fd5cbd6fd73b72b9a344789e8c99bfa792715"},
	66:  {"tier_releases", "71ebc5fe68ad1fb729e45e2e4fe12252fd8a248e74f1d8f240bf4daf422e8c8c"},
	67:  {"npm_cache_observation", "985cd55ef9da315d843710f82e13e8df957a0b68c604cee11d585cd544242e5a"},
	68:  {"job_destination_unanswered", "7b9d4d9a25889f1951078236705c30e8288e50d9889b127d04b047ae192cfacd"},
	69:  {"job_destination_reply_times", "ea906fa6c8c2a5d220d287f83e1e91268a3704879142610a8296f1bf7d7faa54"},
	70:  {"node_architectures", "bf2692e3a86d7c642f0e4af2a0c17045fb6f85af2800e23d2bf8276f3c7a52cf"},
	71:  {"job_test_results", "442ff627433ddfa837e7fb3fb76152ebc360f8b6c36e14089116cacca16a4227"},
	72:  {"usage_export", "67b354d8f1697faca44bb9b4a65dd26ba1b9e8c1e4b815cfbf205e78217a4dd6"},
	73:  {"job_egress", "7b32480a5635e43d130a19fed3db2bea02600f7b741b5b3aa8dfb801d2f05975"},
	74:  {"job_reruns", "19cb0b92fa3568b329394b149230f67ebcd99788d5d4eeae0845da2ca4cafada"},
	75:  {"pool_orders", "8bfcce18490eec6816f9afb51588dbdfa445c035e3aa048b52f062b6a9b62a15"},
	76:  {"pool_join", "1685b7ddd8a53c188305327c041369e2ff90752becc956e887c7b1cd3ea49273"},
	77:  {"lease_holds", "09a0bfc1bde1dde616c329c10a3a0c4e43b636d940779462773ed3395f112541"},
	78:  {"job_alerts", "b4c50e2f7b22ab88eb9e16db8801637e8be50962284888ed346419330b7e5a8e"},
	79:  {"pool_release", "93d44e12bef11ad969e7b3cb48565772ccf29b76293ba70b1b7c78183898df55"},
	80:  {"pool_clearance", "eaadc9ce7310f5c5280218363874f0d7e059bd78f7f9b3a7ce5c4dbee0f2cbde"},
	81:  {"job_history_node", "4ff409a04d0ef6af835e29f6a0a427b7b58be5dcf1dbf9dbe22c57bc4abbbbb0"},
	82:  {"node_cache_stores", "a9c00ca0f9d75ab14385ef87b4707198b8ee1df5f89ed7591a799b9f010f5ec7"},
	83:  {"job_destination_openings", "fd107e847a9d9db2944295d51949832c11c937db34ef89f0945d7a1adb51486c"},
	84:  {"job_stranded", "2edb23e03bd80b48e5199dac2f2538f3cea9ee2ea967dd1ead5ed81ad6ab7f30"},
	85:  {"stranded_recoveries", "08445a20c0e6af409309c5ef579cd4b3c81e8d94c0e86b6603ffe064e209b05e"},
	86:  {"workspaces", "741f7bd44f195f34ba05c506a6e400648bc61056cff6777fcfdfd9ece62622aa"},
	87:  {"edge_sessions", "457599680851e1367f94ff76e5d09b86309f6e4224d0488d490ff08113e6f39b"},
	88:  {"workspace_owner_ids", "131fec35558f97841cd2b88b7871fb26bc208e428fab82242d2c289adc305603"},
	89:  {"node_memory_guard", "c45d0ca2df5ce6c4072427af3cd202201a3a4694b5b483282fb7f3fff98d51cf"},
	90:  {"sealing", "949f9cc6968d3d9ab9f983a3dd1d7d7c8db63aafca0a2baa48372ab19cee83d9"},
	91:  {"workspace_network", "f372e267a95aa3556f890b7faaeac5483dd10b48d2359572ec16ecb096d13070"},
	92:  {"edge_tokens", "8425b3101a5a23d62fd4bdc696c7c356bafe22a9bdde9e3372986438b034b73e"},
	93:  {"edge_github_links", "4f419cbb77482db6e25cf987a0c86bd2000d6022f43a9537e2fc353bfafdd2d3"},
	94:  {"workspace_suspends", "356a8116a4c8d45cb9ee184d6e25784a5b683fccdff96fadab31468cdb6312c8"},
	95:  {"workspace_secrets", "ca5d6d4fb9a392eaadca3aaa197c2670287f251cdec774f8290807870e0a994a"},
	96:  {"workspace_destroy_proofs", "ffc8bdffcfc9cd97408262a3e03b600dc2bc0acfa8a3cdd029f327c3501ec60d"},
	97:  {"workspace_token_refusal", "d235a09cc9974ef8df2669ef9c902c83a8828c92670d2d0cf03a31ed0c3a121a"},
	98:  {"applications", "1be2ddc5b58cc2e1471467d0949706145f56119d0e40a3f32f4c3b149c8a51cd"},
	99:  {"workspace_secret_sources", "e0bcf6c4e6c73164b5d1708e7285420a55722015402538f59ec082b989fb7009"},
	100: {"workspace_secrets_refusal", "cfa3f4b8e0e29dbd642d2db0c6b7d23df497befbaab78e155438de5aef3599e7"},
	101: {"browser_sessions", "999c7d66627fcb493b24168ddea47f949858f22ae29c7bc443c224f32dacf103"},
	102: {"browser_contexts", "548296777de45c85d07f62128de02a276239804824f679fc843010b36466da33"},
	103: {"workspace_removal_guard", "f8aa873eee5035d4c47835f9ad9616361eaaa446c565df58d47dd6867fb5e655"},
	104: {"efs_homes", "1246eb5f444be46fe1c4e74a1ff795d331bf096e989068d155b1ddffd5e3c7df"},
	105: {"browser_live_views", "7960d6408bef08147b80571deb6f1d543f9c9e1c5aa6a95624b09432ea3970e7"},
	106: {"workspace_clone", "9c24b2dcfb2c075862e61ebc39592221872adcf7e542b532c6b21521d43d60fd"},
	107: {"workspace_forks", "5b483f157a7c0c0974b7b9acdced447c0d08950817c152c9f0a1edcf315bbd71"},
	109: {"workspace_conversation", "3ae578730f5e11c51c2bd61823ef986c6f42ebbe6600893471f9d81bd81cf015"},
	108: {"kept_assignments", "48d4c21bee4c9df7cc8469a9125246b335c11832d5072bd46cb1d0fec67ac6be"},
	110: {"efs_home_probes", "23cc3ac22e982a985bca9f8573cc2ed9039d32bb5e97aca09546373fa23eb794"},
	111: {"node_upgrade_claims", "a7bf19d326e90a64fb58a36b14bc622561669ad2fc8c6ec4e045367e1ee7b4a1"},
	112: {"workspace_compute_homes", "470a57c04761cb22b651dfbf5bccf788a25aef2e94b3369d4c2e6c331ec3b166"},
	113: {"workspace_home_unsettled", "0d204b70332e4365cf9f0ea21c9532552c7d43fbf41fb9dcc23f02d1d53350f6"},
	114: {"golden_network", "49b80d354f7f8e86d48db743a21ab0e793b86567485e8f6efa5546743a5b7150"},
	115: {"golden_application", "1eb2628c9e76c44584b8a0c3613f9b2178e6b62d99adc548b0b32ecd0189f722"},
	116: {"application_embed_origins", "8e9bdd0d1872743f88203a5bfc1220c163b064c34763f9522e89aaeff88cca86"},
	117: {"workspace_shares", "936e71c323e63b980e1c06683a2170a0da17686c462273771566635f100ab706"},
	118: {"workspace_schedules", "3bbaf68e01597c712576d170240afe80f0ebc9c1eae8d81526a6ed3124a24116"},
	119: {"golden_components", "8d60bcdce856de03fbfd1bf0a8e16ac91223a1d50e09cd7b458208651dd7cf9c"},
	120: {"node_own_address", "275a6dd40b4cc370f29f36b4f1a68a289d3d178da1ea2e91f9d5d30425b444fb"},
	121: {"application_events", "e7304ee57a3ff4299e9d6dfb67614af1583cdaeda7c74c6aace0f0728651f6a0"},
	122: {"workspace_home_persist_refusal", "fe856f00eda4b0481c5452ee8c8f8dd8199eda4f34034d1d6e91bdbfac7e1c30"},
	123: {"schedule_run_agent_restarts", "53911c02cbb26f04a972acf91d8c59dac452caa8589a44350c33e54e6751fe06"},
	124: {"browser_keepalive", "365050d7b9884261a0912c35889098109379b13075f3beec4de54ac14d6736dd"},
}

func TestNoShippedMigrationHasBeenEdited(t *testing.T) {
	t.Parallel()

	requireTimelineIsFrozen(t, sqliteTimeline, migrationsAreFrozen, "migrationsAreFrozen")
}

// The same rule for the PostgreSQL timeline, which has its own bytes and so its
// own sums — nothing compares a checksum across timelines, and nothing should:
// they are over one engine's own statements. What ties the two together is
// versions and names, which TestBothTimelinesDeclareTheSameVersionsAndNames
// holds, and the derivation, which
// TestEveryPostgresMigrationIsItsSQLiteTwinTranslated holds.
func TestNoShippedPostgresMigrationHasBeenEdited(t *testing.T) {
	t.Parallel()

	requireTimelineIsFrozen(t, pgTimeline, pgMigrationsAreFrozen, "pgMigrationsAreFrozen")
}

// requireTimelineIsFrozen is the comparison itself, against a NAMED timeline and
// its published table.
//
// SHARED RATHER THAN COPIED, because this is the guard that stops a fleet
// failing to start and a second copy of it is a second thing to keep correct.
// The table's Go name is passed in so a failure says which one to edit.
func requireTimelineIsFrozen(
	t *testing.T, tl *timeline, frozen map[int]struct{ Name, Sum string }, table string,
) {
	t.Helper()

	// THE GUARD MUST NOT BE PRE-EMPTED BY THE THING IT GUARDS. A tree with two
	// migrations claiming one version, or a file the embed pattern missed, leaves
	// the set unreadable — and a guard that iterated an empty slice would pass,
	// which is why parsing stores its error rather than failing construction. See
	// timeline.loadErr.
	if tl.loadErr != nil {
		t.Fatalf("the embedded %s migration set did not load, so nothing below was checked: %v",
			tl.engine, tl.loadErr)
	}

	if len(tl.migrations) != len(frozen) {
		t.Errorf("%d %s migrations loaded, %d published; the loop below cannot account for the "+
			"difference on its own", len(tl.migrations), tl.engine, len(frozen))
	}

	seen := make(map[int]bool, len(tl.migrations))

	for _, m := range tl.migrations {
		if seen[m.Version] {
			t.Errorf("migration version %d appears twice", m.Version)
		}

		seen[m.Version] = true

		want, isFrozen := frozen[m.Version]
		if !isFrozen {
			// A NEW migration, which is the one legitimate way this table goes
			// stale. Name it rather than failing silently, so the fix is obvious.
			t.Errorf("%s migration %d (%s) is not in %s; add\n"+
				"\t%d: {%q, %q},",
				tl.engine, m.Version, m.Name, table, m.Version, m.Name, m.checksum())

			continue
		}

		if m.Name != want.Name {
			t.Errorf("migration %d is now named %q, was published as %q; a version is an "+
				"identity and renaming one makes two ledgers disagree about what ran",
				m.Version, m.Name, want.Name)
		}

		if got := m.checksum(); got != want.Sum {
			t.Errorf("migration %d (%s) has been EDITED: checksum %s, published %s.\n"+
				"Migrations are append-only — a ledger written by any earlier build "+
				"records the published sum and will refuse to open. Revert the edit "+
				"and add a new migration instead. Comments and whitespace inside the "+
				"statement count: they are part of the bytes.",
				m.Version, m.Name, got, want.Sum)
		}
	}

	// AND THE TABLE MUST NOT OUTLIVE ITS MIGRATIONS EITHER. A version deleted
	// from the list is the same defect wearing the other face: a ledger that
	// recorded it can never be reconciled with a binary that has forgotten it.
	for version, want := range frozen {
		if !seen[version] {
			t.Errorf("migration %d (%s) has been REMOVED; every ledger that applied it "+
				"records it forever", version, want.Name)
		}
	}
}
