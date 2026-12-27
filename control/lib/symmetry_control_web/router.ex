defmodule SymmetryControlWeb.Router do
  use SymmetryControlWeb, :router

  alias SymmetryControlWeb.Plugs.CredentialAuth
  alias SymmetryControlWeb.Plugs.CsrfOrigin
  alias SymmetryControlWeb.Plugs.ProtocolOperation
  alias SymmetryControlWeb.Plugs.ProtocolVersion

  pipeline :api do
    plug :accepts, ["json"]
    plug ProtocolVersion
    plug ProtocolOperation
  end

  pipeline :user_session do
    plug CredentialAuth, kinds: [:user_session]
  end

  pipeline :user_session_privileged do
    plug CredentialAuth, kinds: [:user_session], privileged: true
  end

  pipeline :instance_token_privileged do
    plug CredentialAuth, kinds: [:instance_token], privileged: true
  end

  pipeline :run_credential do
    plug CredentialAuth, kinds: [:instance_token, :run_token], privileged: true
  end

  pipeline :run_token do
    plug CredentialAuth, kinds: [:run_token], privileged: true
  end

  pipeline :mcp_credential do
    plug CredentialAuth, kinds: [:recall_mcp_token, :run_token], privileged: true, live: true, recall: true
  end

  pipeline :csrf do
    plug CsrfOrigin
  end

  pipeline :portal_shell do
    plug :accepts, ["html"]
  end

  scope "/", SymmetryControlWeb do
    pipe_through :api

    get "/healthz", HealthController, :show
    get "/healthz/live", HealthController, :live
    get "/healthz/ready", HealthController, :ready
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through :api

    get "/auth/config", AuthConfigController, :show
    post "/instances/enroll", InstanceController, :enroll
    post "/instances/:instance_id/re-enroll", InstanceController, :re_enroll
    post "/webhooks/github", WebhookController, :github
    post "/webhooks/azure-devops", WebhookController, :azure_devops
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged, :csrf]

    post "/instances/:instance_id/revoke", InstanceController, :revoke
    post "/instances/:instance_id/poster-authorization", InstanceController, :authorize_poster
    post "/instances/:instance_id/vcs-custody-attestation", InstanceController, :attest_vcs_custody
    post "/harness/bundles", HarnessController, :publish
    post "/instances/:instance_id/harness/approvals", HarnessController, :approve
    post "/harness/merge-proposals/:proposal_id/consent", HarnessController, :consent
    post "/tasks/:task_id/driver", TaskController, :take_driver
    post "/tasks/:task_id/bind", TaskController, :bind
    post "/tasks/:task_id/pause-takeover", TaskController, :pause_take_over
    post "/tasks/:task_id/gdd", TaskController, :gdd
    post "/tasks/:task_id/gdd/human-grants", GddController, :grant_confirmation
    post "/tasks/:task_id/switch", TaskController, :switch_agent
    post "/tasks/:task_id/artifacts", WorkroomController, :pin_artifact
    post "/relay-transfers/:transfer_id/consent", WorkroomController, :consent_relay_transfer
    post "/workrooms/:workroom_id/events/:seq/redact", WorkroomController, :redact
    post "/workrooms/:workroom_id/threads/:thread_id/subscribe", WorkroomController, :subscribe_thread
    post "/workrooms/:workroom_id/threads/:thread_id/summarize", WorkroomController, :summarize_thread
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session]

    get "/workrooms/:workroom_id/events", WorkroomController, :events
    get "/inbox", WorkroomController, :inbox
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged]

    get "/cutover/drain", CutoverController, :show
    get "/cutover/inventory", CutoverController, :inventory
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged, :csrf]

    post "/cutover/drain", CutoverController, :enter
    post "/cutover/drain/exit", CutoverController, :exit
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :instance_token_privileged]

    post "/recall-tokens", RecallTokenController, :create
    post "/archive/ingest", ArchiveController, :ingest
    put "/receipts/stop-proof/:switch_id", RunController, :stop_proof
    put "/receipts/effects/:action_key", RunController, :effect_receipt
    put "/receipts/pr-reviews/:action_key", PrReviewController, :receipt
    get "/pr-reviews/pending", PrReviewController, :pending
    post "/pr-reviews/:request_id/admit", PrReviewController, :admit
    get "/gdd/intents/pending", GddController, :pending
    get "/gdd/stage-requests/pending", GddController, :stage_requests
    post "/gdd/runs/:run_id/freeze-subject", GddController, :freeze_subject
    post "/gdd/intents", GddController, :create
    post "/gdd/intents/:intent_id/admit", GddController, :admit
    post "/gdd/intents/:intent_id/reconcile", GddController, :reconcile
    put "/instances/:instance_id/worktrees/:local_worktree_id", WorktreeController, :register
    post "/instances/:instance_id/heartbeat", WorktreeController, :heartbeat
    post "/instances/:instance_id/worktree-claims/release", WorktreeController, :release
    post "/instances/:instance_id/worktree-claims/no-launch-stop", WorktreeController, :no_launch_stop
    get "/instances/:instance_id/harness/bundle", HarnessController, :current_bundle
    get "/instances/:instance_id/harness/approvals", HarnessController, :approvals
    get "/instances/:instance_id/harness/drift", HarnessController, :drift
    post "/instances/:instance_id/harness/merge-proposals", HarnessController, :submit_proposal
    get "/instances/:instance_id/harness/merge-proposals/:proposal_id", HarnessController, :proposal_status

    post "/instances/:instance_id/harness/merge-proposals/:proposal_id/applied",
         HarnessController,
         :proposal_applied

    post "/instances/:instance_id/harness/merge-proposals/:proposal_id/release-admission",
         HarnessController,
         :proposal_release_admission

    get "/instances/:instance_id/credentials/:name", CredentialController, :show
    get "/switches/:switch_id", WorkroomController, :show_switch_handoff
    put "/receipts/switch-completion/:switch_id", WorkroomController, :switch_completion
    put "/switches/:switch_id/resumed", WorkroomController, :record_switch_resumed
    post "/workrooms/:workroom_id/admit", WorkroomController, :admit_next
    post "/tasks/:task_id/relay-transfers", WorkroomController, :stage_relay_candidate
    get "/relay-transfers/:transfer_id", WorkroomController, :show_relay_transfer
    post "/relay-transfers/:transfer_id/reserve", WorkroomController, :reserve_relay_transfer
    post "/relay-transfers/:transfer_id/reconcile", WorkroomController, :reconcile_relay_transfer
    post "/relay-transfers/:transfer_id/complete", WorkroomController, :complete_relay_transfer
    put "/tasks/:task_id/diff", WorkroomController, :update_diff_projection
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :run_credential]

    put "/runs/:run_id/terminal/:transition_id", RunController, :terminal
    post "/runs/:run_id/progress", RunController, :record_progress
    post "/runs/:run_id/turns", RunController, :start_turn
    put "/runs/:run_id/steer/:command_id/applied", RunController, :steer_applied
    put "/runs/:run_id/steer/:command_id/unapplied", RunController, :steer_unapplied
    post "/runs/:run_id/room-messages", RunController, :room_message
    post "/runs/:run_id/room-held-drafts", RunController, :room_held_draft
    post "/runs/:run_id/approvals", RunController, :request_approval
  end

  scope "/mcp", SymmetryControlWeb do
    pipe_through [:api, :mcp_credential]

    post "/symmetry", McpController, :handle
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :mcp_credential]

    post "/archive/search", ArchiveController, :search
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged, :csrf]

    post "/archive/quarantine", ArchiveController, :quarantine
    post "/archive/dreaming/:project_id", ArchiveController, :dream
    get "/archive/memory-notes", ArchiveController, :memory_notes
    post "/archive/memory-revisions/:revision_id/approve", ArchiveController, :approve
    post "/archive/memory-revisions/:revision_id/reject", ArchiveController, :reject
    post "/archive/memory-notes/:note_id/supersede", ArchiveController, :supersede
    post "/archive/memory-notes/:note_id/edit", ArchiveController, :edit
  end

  scope "/portal/api/auth", SymmetryControlWeb do
    pipe_through :api

    post "/login/start", AuthController, :login_start
    post "/session", AuthController, :create_session
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session]

    get "/session", AuthController, :show
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged]

    get "/instances/:instance_id/harness/drift", HarnessController, :user_drift
    get "/inbox", PortalApiController, :inbox
    get "/board", PortalApiController, :board
    get "/workrooms/:workroom_id/overview", PortalApiController, :workroom_overview
    get "/archive/sessions", PortalApiController, :sessions
    get "/archive/sessions/:session_id/turns", PortalApiController, :session_turns
    get "/archive/memory-notes", PortalApiController, :memory_notes
    get "/archive/memory-notes/:note_id/revisions", PortalApiController, :memory_note_revisions
    get "/fleet", PortalApiController, :fleet
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session, :csrf]

    post "/logout", AuthController, :logout
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged, :csrf]

    post "/ws-grant", WsGrantController, :create
    post "/tasks", PortalApiController, :create_task
    put "/tasks/:task_id/state", PortalApiController, :update_task_state
    post "/archive/memory-notes/:note_id/pin", PortalApiController, :pin_memory_note
    post "/workrooms/:workroom_id/relay-invite", PortalApiController, :relay_invite
  end

  if Mix.env() in [:dev, :test] do
    scope "/portal/api/auth", SymmetryControlWeb do
      pipe_through :api

      post "/dev-login", DevAuthController, :create
    end
  end

  scope "/portal", SymmetryControlWeb do
    pipe_through :portal_shell

    get "/", PortalShellController, :index
    get "/auth/callback", PortalShellController, :index
    get "/*path", PortalShellController, :index
  end
end
