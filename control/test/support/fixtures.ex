defmodule SymmetryControl.Fixtures do
  @moduledoc """
  Accounts, projects, worktrees and tasks. Public production functions wherever one
  exists; direct inserts only for rows that have no creation API.

  A user is a `%User{}`. `sign_in/1` returns its real session `Credential` (the raw
  token is `credential.raw_token`). `enroll/2` returns
  `%{id:, token:, credential:, record:}` through real Entra enrollment (rate limited
  to 20 per user per hour). The default team is seeded once by `test_helper.exs`.
  For runs, turns and stops use `SymmetryControl.ExecutionWorld`.
  """

  alias SymmetryControl.Accounts
  alias SymmetryControl.Automation.Trigger
  alias SymmetryControl.Db
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Worktrees

  def unique(prefix), do: "#{prefix}-#{System.unique_integer([:positive])}"

  @doc "A random 40-hex commit id."
  def oid, do: Base.encode16(:crypto.strong_rand_bytes(20), case: :lower)

  def sha256(value), do: Base.encode16(:crypto.hash(:sha256, value), case: :lower)

  def team, do: Accounts.ensure_team!()

  def user(claims \\ %{}) do
    Accounts.upsert_user!(
      Map.merge(
        %{
          "tid" => EntraStub.tenant(),
          "oid" => Ecto.UUID.generate(),
          "email" => "#{unique("user")}@example.com",
          "name" => "Test User"
        },
        claims
      )
    )
  end

  def sign_in(user \\ user()) do
    {:ok, _session, token} = Accounts.create_session(user)
    {:ok, credential} = Accounts.authenticate_session(token)
    credential
  end

  @doc "Attributes accepted by `Accounts.enroll_instance/2`."
  def instance_attrs(overrides \\ %{}) do
    Map.merge(
      %{
        instance_kind: "member",
        hostname: unique("host"),
        os: "linux",
        arch: "amd64",
        machine_fingerprint: unique("machine")
      },
      Map.new(overrides)
    )
  end

  def enroll(user \\ user(), attrs \\ %{}) do
    EntraStub.ensure_jwks!()

    token =
      EntraStub.enrollment_token(%{
        "tid" => user.entra_tid,
        "oid" => user.entra_oid,
        "email" => user.email,
        "name" => user.display_name
      })

    {:ok, %{instance: instance, token: raw}} = Accounts.enroll_instance(token, instance_attrs(attrs))
    {:ok, credential} = Accounts.authenticate_instance(raw)
    %{id: instance.id, token: raw, credential: credential, record: instance}
  end

  @doc "A recall token minted by a member instance: `%{token:, credential:, record:}`."
  def recall(instance, ttl_seconds \\ 3_600) do
    {:ok, %{token: record, raw_token: raw}} = Accounts.create_recall_token(instance.credential, ttl_seconds)
    {:ok, credential} = Accounts.authenticate_recall(raw)
    %{token: raw, credential: credential, record: record}
  end

  def project(attrs \\ %{}) do
    slug = unique("project")
    Db.insert!("projects", Map.merge(%{team_id: team().id, name: slug, slug: slug}, Map.new(attrs)))
  end

  def repository(project_id, attrs \\ %{}) do
    name = "acme/#{unique("repo")}"

    Db.insert!(
      "repositories",
      Map.merge(
        %{project_id: project_id, provider: "github", external_id: name, full_name: name, default_branch: "main"},
        Map.new(attrs)
      )
    )
  end

  @doc "An enabled webhook trigger; returns `{trigger, secret}`."
  def trigger(repository_id, attrs \\ %{}) do
    secret = unique("hook-secret")

    trigger =
      struct!(
        %Trigger{
          id: Ecto.UUID.generate(),
          repository_id: repository_id,
          provider: "github",
          subscription_id: unique("hook"),
          secret_ciphertext: secret,
          secret_sha256: :crypto.hash(:sha256, secret),
          trigger_policy_rev: 1,
          enabled: true
        },
        attrs
      )

    {Repo.insert!(trigger), secret}
  end

  def bundle_revision(attrs \\ %{}) do
    revision = System.unique_integer([:positive])

    Db.insert!(
      "harness_bundle_revisions",
      Map.merge(
        %{
          team_id: team().id,
          revision: revision,
          bundle_oid: oid(),
          manifest: %{},
          manifest_sha256: sha256("bundle-#{revision}")
        },
        Map.new(attrs)
      )
    )
  end

  @doc "The daemon's heartbeat body naming `local_ids` as read-only worktrees."
  def worktree_heartbeat(instance, local_ids) do
    %{
      "instance_id" => instance.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => Enum.map(local_ids, &%{"local_worktree_id" => &1, "read_only" => %{}}),
      "harness" => %{},
      "harnesses" => []
    }
  end

  @doc "The daemon's registration body for one physical worktree."
  def worktree_registration(instance, local_id \\ sha256(unique("worktree"))) do
    path = "/srv/#{local_id}"

    %{
      "schema_version" => "symmetry.v2.worktree_registration",
      "instance_id" => instance.id,
      "worktree_id" => local_id,
      "git_dir_fs_id" => "gitdir-#{local_id}",
      "toplevel_fs_id" => "toplevel-#{local_id}",
      "git_common_dir_fs_id" => "common-#{local_id}",
      "toplevel" => path,
      "git_dir" => path <> "/.git",
      "display_path" => path
    }
  end

  @doc "Registers a worktree as the instance: `%{id:, local_id:}`."
  def worktree(instance) do
    body = worktree_registration(instance)
    {:ok, {:created, ack}} = Worktrees.register(body, instance.credential)
    %{id: ack.worktree_id, local_id: body["worktree_id"]}
  end

  @doc "`Tasks.create!(:portal, ..)` driven by `user`: `%{task:, workroom:, event:}`."
  def task(project_id, user, attrs \\ %{}) do
    Tasks.create!(
      :portal,
      Map.merge(
        %{
          project_id: project_id,
          title: unique("task"),
          driver_user_id: user.id,
          author_user_id: user.id,
          default_agent_profile: "codex",
          contract: "Initial contract"
        },
        Map.new(attrs)
      )
    )
  end

  @doc "A standalone room that has no Task yet."
  def room(project_id, attrs \\ %{}) do
    {:ok, room} = Messages.create(project_id, Map.merge(%{default_agent_profile: "codex"}, Map.new(attrs)))
    room
  end
end
