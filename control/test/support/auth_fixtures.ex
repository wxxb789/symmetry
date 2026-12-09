defmodule SymmetryControl.AuthFixtures do
  @moduledoc false

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.RecallToken
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Accounts.UserSession
  alias SymmetryControl.Repo

  def user(overrides \\ %{}) do
    claims =
      Map.merge(
        %{
          "tid" => SymmetryControl.AuthCase.tenant() || "11111111-2222-3333-4444-555555555555",
          "oid" => Ecto.UUID.generate(),
          "email" => "user-#{System.unique_integer([:positive])}@example.com",
          "name" => "Test User"
        },
        overrides
      )

    Accounts.upsert_user!(claims)
  end

  def session_token(user) do
    {:ok, session, raw_token} = Accounts.create_session(user)
    {session, raw_token}
  end

  def instance(user, overrides \\ %{}) do
    raw_token = Token.random("sym_inst_", 32)

    attrs =
      Map.merge(
        %{
          owner_user_id: user.id,
          instance_kind: "member",
          hostname: "host-#{System.unique_integer([:positive])}",
          os: "windows",
          arch: "amd64",
          machine_fingerprint: "machine:#{System.unique_integer([:positive])}",
          token_sha256: Token.hash(raw_token),
          token_expires_at: DateTime.shift(DateTime.utc_now(), hour: 1),
          status: "active"
        },
        overrides
      )

    {Repo.insert!(Instance.changeset(%Instance{}, attrs)), raw_token}
  end

  def recall_token(user, instance, overrides \\ %{}) do
    raw_token = Token.random("sym_recall_", 32)

    attrs =
      Map.merge(
        %{
          user_id: user.id,
          parent_instance_id: instance.id,
          token_sha256: Token.hash(raw_token),
          expires_at: DateTime.shift(DateTime.utc_now(), hour: 1)
        },
        overrides
      )

    {Repo.insert!(RecallToken.changeset(%RecallToken{}, attrs)), raw_token}
  end

  def user_session(user, overrides \\ %{}) do
    raw_token = Token.random("sym_sess_", 32)

    attrs =
      Map.merge(
        %{
          user_id: user.id,
          token_sha256: Token.hash(raw_token),
          expires_at: DateTime.shift(DateTime.utc_now(), hour: 1),
          created_at: DateTime.utc_now()
        },
        overrides
      )

    {Repo.insert!(UserSession.changeset(%UserSession{}, attrs)), raw_token}
  end

  def run(instance, overrides \\ %{}) do
    team = Accounts.ensure_team!()

    unique = [:positive] |> System.unique_integer() |> Integer.to_string()

    project =
      "projects"
      |> Repo.insert_all([%{team_id: Ecto.UUID.dump!(team.id), name: "Project", slug: "project-#{unique}"}],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    workroom =
      "workrooms"
      |> Repo.insert_all([%{project_id: project.id}], returning: [:id])
      |> elem(1)
      |> hd()

    request =
      "execution_requests"
      |> Repo.insert_all(
        [
          %{
            workroom_id: workroom.id,
            kind: "chat_turn",
            disposition: "wake",
            access_mode: "writer",
            cause_event_seq: System.unique_integer([:positive]),
            epoch_id: 0
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    claim_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)
    expires_at = Map.get(overrides, :expires_at, DateTime.shift(DateTime.utc_now(), minute: 5))

    run =
      "runs"
      |> Repo.insert_all(
        [
          %{
            execution_request_id: request.id,
            instance_id: Ecto.UUID.dump!(instance.id),
            generation: 1,
            claim_id: Ecto.UUID.dump!(claim_id),
            access_mode: "writer",
            state: "running"
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.insert_all("leases", [
      %{
        run_id: run.id,
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: 0,
        expires_at: expires_at
      }
    ])

    %{run_id: Ecto.UUID.load!(run.id), claim_id: claim_id, run_token: run_token, instance: instance}
  end

  def base_claims(overrides \\ %{}) do
    now = System.system_time(:second)
    tenant = SymmetryControl.AuthCase.tenant()
    client = SymmetryControl.AuthCase.client()

    Map.merge(
      %{
        "iss" => "https://login.microsoftonline.com/#{tenant}/v2.0",
        "aud" => client,
        "tid" => tenant,
        "oid" => Ecto.UUID.generate(),
        "sub" => "subject-#{System.unique_integer([:positive])}",
        "ver" => "2.0",
        "iat" => now,
        "nbf" => now - 5,
        "exp" => now + 600,
        "email" => "member@example.com",
        "name" => "Member",
        "roles" => ["Symmetry.Admin"]
      },
      overrides
    )
  end

  def enrollment_claims(overrides \\ %{}) do
    base_claims(
      Map.merge(
        %{
          "scp" => "Instance.Enroll",
          "azp" => SymmetryControl.AuthCase.client(),
          "idtyp" => "user"
        },
        overrides
      )
    )
  end

  def sign(claims) do
    SymmetryControl.TestKeys.sign(SymmetryControl.AuthCase.key(), claims)
  end

  def id_token(overrides \\ %{}), do: sign(base_claims(overrides))
  def enrollment_token(overrides \\ %{}), do: sign(enrollment_claims(overrides))
end
