defmodule SymmetryControl.Harness do
  @moduledoc """
  Team Harness Bundle revisions, executable artifact approvals, mixed-config
  merge proposals, and per-instance drift/provenance readback.

  A revision is immutable and content-addressed by `manifest_sha256`: republishing
  identical content returns the existing revision instead of creating a second
  authority. Control recomputes every artifact and manifest digest from the
  submitted bytes before deduplication, so a caller cannot publish a digest that
  does not identify what it stored. Publishing or approving anything that can
  execute code requires an explicit acknowledgement, and consent is bound to the
  exact reviewed preview.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.HarnessArtifacts
  alias SymmetryControl.Repo

  @proposal_states ["pending", "consented", "applied", "superseded"]
  @drift_keys ["missing", "modified", "untracked", "pending_approval", "merge_required"]

  @spec current_bundle(String.t()) :: {:ok, map()} | {:error, :instance_not_found}
  def current_bundle(instance_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id} ->
        {:ok, %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle_for_team(team_id)}}
    end
  end

  @doc """
  Returns the exact bundle revision bound to a run (`runs.bundle_revision_id`)
  when `run_id` is supplied, or a specific `revision_id` for the instance's team.
  Fails closed when the requested run or revision does not belong to the
  instance/team.
  """
  @spec bundle_for_instance(String.t(), map()) :: {:ok, map()} | {:error, term()}
  def bundle_for_instance(instance_id, params) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{id: instance_bin, team_id: team_id} ->
        cond do
          is_binary(params["run_id"]) and params["run_id"] != "" ->
            bundle_for_run(instance_bin, team_id, params["run_id"])

          is_binary(params["revision_id"]) and params["revision_id"] != "" ->
            bundle_by_id(team_id, params["revision_id"])

          true ->
            {:ok, %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle_for_team(team_id)}}
        end
    end
  end

  defp bundle_for_run(instance_bin, team_id, run_id) do
    case dump_uuid(run_id) do
      nil ->
        {:error, :run_not_found}

      run_bin ->
        Repo.transaction(fn ->
          run =
            Repo.one(
              from r in "runs",
                where: r.id == ^run_bin and r.instance_id == ^instance_bin,
                select: %{id: r.id, bundle_revision_id: r.bundle_revision_id},
                lock: "FOR UPDATE"
            )

          case run do
            nil ->
              Repo.rollback(:run_not_found)

            %{bundle_revision_id: nil} ->
              case bundle_for_team(team_id) do
                nil ->
                  %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => nil}

                bundle ->
                  rev_bin = dump_uuid(bundle["revision_id"])

                  Repo.update_all(
                    from(r in "runs", where: r.id == ^run.id and is_nil(r.bundle_revision_id)),
                    set: [bundle_revision_id: rev_bin, updated_at: now()]
                  )

                  %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle}
              end

            %{bundle_revision_id: rev_bin} ->
              case bundle_by_binary_id(team_id, rev_bin) do
                {:ok, payload} -> payload
                {:error, reason} -> Repo.rollback(reason)
              end
          end
        end)
    end
  end

  defp bundle_by_id(team_id, revision_id) do
    case dump_uuid(revision_id) do
      nil -> {:error, :bundle_revision_not_found}
      rev_bin -> bundle_by_binary_id(team_id, rev_bin)
    end
  end

  defp bundle_by_binary_id(team_id, rev_bin) do
    row =
      Repo.one(
        from(r in "harness_bundle_revisions",
          where: r.id == ^rev_bin and r.team_id == ^team_id and not is_nil(r.manifest_sha256),
          select: %{
            id: r.id,
            revision: r.revision,
            manifest_sha256: r.manifest_sha256,
            bundle_oid: r.bundle_oid,
            manifest: r.manifest,
            approved_by_user_id: r.approved_by_user_id,
            approved_at: r.approved_at
          }
        )
      )

    case row do
      nil ->
        {:error, :bundle_revision_not_found}

      found ->
        {:ok, %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => format_bundle_row(found)}}
    end
  end

  @spec publish(map(), Credential.t()) :: {:ok, {:created | :replayed, map()}} | {:error, term()}
  def publish(body, %Credential{kind: :user_session, user_id: user_id}) do
    revision = body["revision"] || %{}
    submitted = revision["artifacts"] || []

    with :ok <- validate_artifacts(submitted),
         {:ok, artifacts} <- HarnessArtifacts.canonicalize(submitted),
         :ok <- HarnessArtifacts.verify_manifest(artifacts, revision["manifest_sha256"]),
         :ok <-
           require_executable_acknowledgement(
             HarnessArtifacts.executable?(artifacts),
             body["executable_change_acknowledged"]
           ) do
      team_id = team_for_user!(user_id)
      manifest_sha256 = HarnessArtifacts.manifest_digest(artifacts)

      Repo.transaction(fn ->
        lock_team!(team_id)

        existing =
          Repo.one(
            from r in "harness_bundle_revisions",
              where: r.team_id == ^team_id and r.manifest_sha256 == ^manifest_sha256,
              select: %{id: r.id, revision: r.revision, manifest_sha256: r.manifest_sha256, bundle_oid: r.bundle_oid}
          )

        if existing do
          {:replayed, bundle_response(team_id)}
        else
          next_revision =
            Repo.one(
              from r in "harness_bundle_revisions",
                where: r.team_id == ^team_id,
                select: max(r.revision)
            ) || 0

          Repo.insert_all(
            "harness_bundle_revisions",
            [
              %{
                team_id: team_id,
                revision: next_revision + 1,
                bundle_oid: revision["git_commit_oid"] || "",
                manifest: %{"artifacts" => HarnessArtifacts.wire(artifacts)},
                manifest_sha256: manifest_sha256,
                origin: "ui",
                note: body["note"] || "",
                executable_change: HarnessArtifacts.executable?(artifacts),
                approved_by_user_id: dump_uuid(user_id),
                approved_at: now(),
                inserted_at: now()
              }
            ],
            returning: [:id]
          )

          {:created, bundle_response(team_id)}
        end
      end)
    end
  end

  def publish(_body, _credential), do: {:error, :unauthorized}

  @spec approvals(String.t()) :: {:ok, map()} | {:error, :instance_not_found}
  def approvals(instance_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id} ->
        approvals_for_team(team_id)
    end
  end

  @spec approve(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def approve(instance_id, body, %Credential{kind: :user_session, user_id: user_id}) do
    with :ok <- require_approval_acknowledgement(body["executable_change_acknowledged"]),
         caller_team_id when not is_nil(caller_team_id) <- team_of_user(user_id),
         %{team_id: ^caller_team_id} <- team_instance_context(instance_id, caller_team_id) do
      bundle = bundle_for_team(caller_team_id)

      cond do
        is_nil(bundle) ->
          {:error, :harness_bundle_missing}

        not artifact_in_bundle?(bundle, body["artifact_id"], body["content_sha256"]) ->
          {:error, :artifact_not_in_bundle}

        true ->
          now = now()

          Repo.insert_all(
            "harness_artifact_approvals",
            [
              %{
                team_id: caller_team_id,
                artifact_id: body["artifact_id"],
                content_sha256: body["content_sha256"],
                approved_by_user_id: dump_uuid(user_id),
                approved_at: now,
                inserted_at: now,
                updated_at: now
              }
            ],
            on_conflict: {:replace, [:approved_by_user_id, :approved_at, :revoked_at, :updated_at]},
            conflict_target: [:team_id, :artifact_id, :content_sha256]
          )

          approvals_for_team(caller_team_id)
      end
    else
      nil -> {:error, :instance_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def approve(_instance_id, _body, _credential), do: {:error, :unauthorized}

  @spec submit_proposal(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def submit_proposal(instance_id, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id, id: instance_bin} ->
        preview = proposal_preview_sha256(body)

        if body["preview_sha256"] != "" and body["preview_sha256"] != preview do
          {:error, :proposal_preview_mismatch}
        else
          Repo.transaction(fn ->
            existing =
              Repo.one(
                from p in "harness_merge_proposals",
                  where: p.instance_id == ^instance_bin and p.proposal_id == ^body["proposal_id"],
                  select: %{
                    id: p.id,
                    state: p.state,
                    preview_sha256: p.preview_sha256,
                    apply_admitted_preview_sha256: p.apply_admitted_preview_sha256,
                    apply_attempt_id: p.apply_attempt_id
                  },
                  lock: "FOR UPDATE"
              )

            cond do
              is_nil(existing) ->
                now = now()

                Repo.insert_all("harness_merge_proposals", [
                  %{
                    team_id: team_id,
                    instance_id: instance_bin,
                    proposal_id: body["proposal_id"],
                    artifact_id: body["artifact_id"],
                    target_path: body["target_path"],
                    bundle_revision_id: cast_uuid(body["bundle_revision_id"]),
                    manifest_sha256: body["manifest_sha256"],
                    content_sha256: body["content_sha256"],
                    base_content_sha256: body["base_content_sha256"] || "",
                    unified_diff: body["unified_diff"],
                    managed_keys: body["managed_keys"] || [],
                    managed_patch: body["managed_patch"] || "",
                    preview_sha256: preview,
                    state: "pending",
                    inserted_at: now,
                    updated_at: now
                  }
                ])

                proposal_ack(body["proposal_id"], body["artifact_id"], "pending", preview, now)

              existing.state in ["pending", "consented"] and existing.preview_sha256 == preview ->
                proposal_ack(body["proposal_id"], body["artifact_id"], existing.state, existing.preview_sha256, now())

              existing.state == "consented" and
                is_binary(existing.apply_admitted_preview_sha256) and
                  existing.apply_admitted_preview_sha256 == existing.preview_sha256 ->
                # An exact consented preview was already admitted for local apply;
                # do not silently reset consent while the local effect is in flight.
                Repo.rollback(:proposal_apply_in_flight)

              existing.state in ["pending", "consented"] ->
                now = now()

                # The preview changed after review: the earlier consent is void.
                Repo.update_all(
                  from(p in "harness_merge_proposals", where: p.id == ^existing.id),
                  set: [
                    unified_diff: body["unified_diff"],
                    managed_patch: body["managed_patch"] || "",
                    content_sha256: body["content_sha256"],
                    base_content_sha256: body["base_content_sha256"] || "",
                    manifest_sha256: body["manifest_sha256"],
                    preview_sha256: preview,
                    apply_admitted_preview_sha256: nil,
                    apply_attempt_id: nil,
                    state: "pending",
                    consented_by_user_id: nil,
                    consented_at: nil,
                    updated_at: now
                  ]
                )

                proposal_ack(body["proposal_id"], body["artifact_id"], "pending", preview, now)

              true ->
                Repo.rollback(:proposal_already_decided)
            end
          end)
        end
    end
  end

  def submit_proposal(_instance_id, _body, _credential), do: {:error, :unauthorized}

  @spec proposal_status(String.t(), String.t(), Credential.t(), String.t() | nil, keyword()) ::
          {:ok, map()} | {:error, term()}
  def proposal_status(instance_id, proposal_id, credential, expected_preview_sha256 \\ nil, opts \\ [])

  def proposal_status(
        instance_id,
        proposal_id,
        %Credential{kind: :instance_token, instance_id: instance_id},
        expected_preview_sha256,
        opts
      ) do
    admit? = Keyword.get(opts, :admit, false)
    attempt_id = normalize_attempt_id(Keyword.get(opts, :attempt_id))

    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{id: instance_bin, team_id: team_id} ->
        cond do
          not is_binary(expected_preview_sha256) or String.trim(expected_preview_sha256) == "" ->
            {:error, :proposal_preview_mismatch}

          admit? and is_nil(attempt_id) ->
            {:error, :proposal_apply_attempt_required}

          true ->
            Repo.transaction(fn ->
              proposal = lock_proposal_row(team_id, instance_bin, proposal_id)
              if is_nil(proposal), do: Repo.rollback(:proposal_not_found)

              if proposal.preview_sha256 != expected_preview_sha256 do
                Repo.rollback(:proposal_preview_mismatch)
              end

              admit_or_read_proposal(proposal, expected_preview_sha256, admit?, attempt_id)
            end)
        end
    end
  end

  def proposal_status(_instance_id, _proposal_id, _credential, _expected, _opts), do: {:error, :unauthorized}

  defp admit_or_read_proposal(proposal, _expected_preview_sha256, false, _attempt_id) do
    proposal_ack(proposal.proposal_id, proposal.artifact_id, proposal.state, proposal.preview_sha256, proposal.updated_at)
  end

  defp admit_or_read_proposal(%{state: "consented"} = proposal, expected_preview_sha256, true, attempt_id) do
    cond do
      is_nil(proposal.apply_admitted_preview_sha256) ->
        now = now()

        Repo.update_all(
          from(p in "harness_merge_proposals", where: p.id == ^proposal.id),
          set: [
            apply_admitted_preview_sha256: expected_preview_sha256,
            apply_attempt_id: attempt_id,
            updated_at: now
          ]
        )

        proposal_ack(proposal.proposal_id, proposal.artifact_id, proposal.state, proposal.preview_sha256, now)

      proposal.apply_admitted_preview_sha256 == expected_preview_sha256 and
          proposal.apply_attempt_id == attempt_id ->
        proposal_ack(
          proposal.proposal_id,
          proposal.artifact_id,
          proposal.state,
          proposal.preview_sha256,
          proposal.updated_at
        )

      true ->
        Repo.rollback(:proposal_apply_in_flight)
    end
  end

  defp admit_or_read_proposal(proposal, _expected_preview_sha256, true, _attempt_id) do
    proposal_ack(proposal.proposal_id, proposal.artifact_id, proposal.state, proposal.preview_sha256, proposal.updated_at)
  end

  @doc """
  Releases an in-flight apply admission ONLY for the exact owning `attempt_id`
  when the proposal is still `consented` and its admitted digest matches
  `expected_preview_sha256`. Prevents a competing invocation from releasing
  another attempt's admission while allowing the owning attempt to cleanly
  release after proving no local write occurred.
  """
  @spec release_apply_admission(String.t(), String.t(), Credential.t(), String.t() | nil, String.t() | nil) ::
          {:ok, map()} | {:error, term()}
  def release_apply_admission(instance_id, proposal_id, credential, expected_preview_sha256 \\ nil, attempt_id \\ nil)

  def release_apply_admission(
        instance_id,
        proposal_id,
        %Credential{kind: :instance_token, instance_id: instance_id},
        expected_preview_sha256,
        attempt_id
      ) do
    attempt_id = normalize_attempt_id(attempt_id)

    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{id: instance_bin, team_id: team_id} ->
        cond do
          not is_binary(expected_preview_sha256) or String.trim(expected_preview_sha256) == "" ->
            {:error, :proposal_preview_mismatch}

          is_nil(attempt_id) ->
            {:error, :proposal_apply_attempt_required}

          true ->
            Repo.transaction(fn ->
              proposal = lock_proposal_row(team_id, instance_bin, proposal_id)
              if is_nil(proposal), do: Repo.rollback(:proposal_not_found)

              cond do
                proposal.preview_sha256 != expected_preview_sha256 ->
                  Repo.rollback(:proposal_preview_mismatch)

                proposal.state == "consented" and
                  proposal.apply_admitted_preview_sha256 == expected_preview_sha256 and
                    proposal.apply_attempt_id == attempt_id ->
                  now = now()

                  Repo.update_all(
                    from(p in "harness_merge_proposals", where: p.id == ^proposal.id),
                    set: [apply_admitted_preview_sha256: nil, apply_attempt_id: nil, updated_at: now]
                  )

                  proposal_ack(proposal.proposal_id, proposal.artifact_id, "consented", proposal.preview_sha256, now)

                proposal.state == "consented" and is_nil(proposal.apply_admitted_preview_sha256) ->
                  proposal_ack(
                    proposal.proposal_id,
                    proposal.artifact_id,
                    "consented",
                    proposal.preview_sha256,
                    proposal.updated_at
                  )

                proposal.state == "consented" ->
                  Repo.rollback(:proposal_apply_in_flight)

                true ->
                  Repo.rollback(:proposal_already_decided)
              end
            end)
        end
    end
  end

  def release_apply_admission(_instance_id, _proposal_id, _credential, _expected, _attempt_id),
    do: {:error, :unauthorized}

  @spec mark_applied(String.t(), String.t(), Credential.t(), String.t() | nil, String.t() | nil) ::
          {:ok, map()} | {:error, term()}
  def mark_applied(instance_id, proposal_id, credential, expected_preview_sha256 \\ nil, attempt_id \\ nil)

  def mark_applied(
        instance_id,
        proposal_id,
        %Credential{kind: :instance_token, instance_id: instance_id},
        expected_preview_sha256,
        attempt_id
      ) do
    attempt_id = normalize_attempt_id(attempt_id)

    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{id: instance_bin, team_id: team_id} ->
        cond do
          not is_binary(expected_preview_sha256) or String.trim(expected_preview_sha256) == "" ->
            {:error, :proposal_preview_mismatch}

          is_nil(attempt_id) ->
            {:error, :proposal_apply_attempt_required}

          true ->
            Repo.transaction(fn ->
              proposal = lock_proposal_row(team_id, instance_bin, proposal_id)
              if is_nil(proposal), do: Repo.rollback(:proposal_not_found)

              cond do
                proposal.preview_sha256 != expected_preview_sha256 ->
                  Repo.rollback(:proposal_preview_mismatch)

                proposal.state == "applied" ->
                  proposal_ack(
                    proposal.proposal_id,
                    proposal.artifact_id,
                    "applied",
                    proposal.preview_sha256,
                    proposal.updated_at
                  )

                # Strict settlement: require an existing matching apply admission
                # bound to the exact owning `attempt_id`.
                proposal.state == "consented" and
                  proposal.apply_admitted_preview_sha256 == expected_preview_sha256 and
                    proposal.apply_attempt_id == attempt_id ->
                  now = now()

                  Repo.update_all(
                    from(p in "harness_merge_proposals", where: p.id == ^proposal.id),
                    set: [
                      state: "applied",
                      applied_at: now,
                      updated_at: now
                    ]
                  )

                  proposal_ack(proposal.proposal_id, proposal.artifact_id, "applied", proposal.preview_sha256, now)

                proposal.state == "consented" and is_nil(proposal.apply_admitted_preview_sha256) ->
                  Repo.rollback(:proposal_apply_not_admitted)

                proposal.state == "consented" ->
                  Repo.rollback(:proposal_apply_in_flight)

                true ->
                  Repo.rollback(:proposal_not_consented)
              end
            end)
        end
    end
  end

  def mark_applied(_instance_id, _proposal_id, _credential, _expected, _attempt_id), do: {:error, :unauthorized}

  @spec consent(String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def consent(proposal_id, body, %Credential{kind: :user_session, user_id: user_id}) do
    if body["consent"] == true do
      team_id = team_for_user!(user_id)
      instance_bin = dump_uuid(body["instance_id"])

      # Personal mixed-config consent belongs to the instance's own owner, not to
      # any same-team member who happens to see the proposal id.
      case Repo.one(
             from i in "instances",
               where: i.id == ^instance_bin and i.owner_user_id == ^dump_uuid(user_id),
               select: i.id
           ) do
        nil ->
          {:error, :proposal_not_found}

        _instance ->
          do_consent(proposal_id, body, team_id, instance_bin, user_id)
      end
    else
      {:error, :consent_required}
    end
  end

  def consent(_proposal_id, _body, _credential), do: {:error, :unauthorized}

  defp do_consent(proposal_id, body, team_id, instance_bin, user_id) do
    Repo.transaction(fn ->
      proposal =
        Repo.one(
          from p in "harness_merge_proposals",
            where:
              p.proposal_id == ^proposal_id and p.team_id == ^team_id and
                p.instance_id == ^instance_bin,
            select: %{
              id: p.id,
              artifact_id: p.artifact_id,
              state: p.state,
              preview_sha256: p.preview_sha256
            },
            lock: "FOR UPDATE"
        )

      cond do
        is_nil(proposal) ->
          Repo.rollback(:proposal_not_found)

        proposal.preview_sha256 != body["proposal_sha256"] ->
          Repo.rollback(:proposal_preview_mismatch)

        proposal.state == "consented" ->
          proposal_ack(proposal_id, proposal.artifact_id, "consented", proposal.preview_sha256, now())

        proposal.state != "pending" ->
          Repo.rollback(:proposal_already_decided)

        true ->
          now = now()

          Repo.update_all(
            from(p in "harness_merge_proposals", where: p.id == ^proposal.id),
            set: [
              state: "consented",
              consented_by_user_id: dump_uuid(user_id),
              consented_at: now,
              updated_at: now
            ]
          )

          proposal_ack(proposal_id, proposal.artifact_id, "consented", proposal.preview_sha256, now)
      end
    end)
  end

  @spec drift(String.t()) :: {:ok, map()} | {:error, :harness_status_missing | :instance_not_found}
  def drift(instance_id) do
    case instance_context(instance_id) do
      nil -> {:error, :instance_not_found}
      context -> build_drift(instance_id, context)
    end
  end

  @spec drift_for_user(String.t(), String.t()) ::
          {:ok, map()} | {:error, :harness_status_missing | :instance_not_found | :unauthorized}
  def drift_for_user(instance_id, user_id) do
    case instance_context(instance_id) do
      nil ->
        {:error, :instance_not_found}

      %{team_id: team_id} ->
        if team_id == team_of_user(user_id) do
          build_drift(instance_id, instance_context(instance_id))
        else
          {:error, :unauthorized}
        end
    end
  end

  defp build_drift(instance_id, %{id: instance_bin}) do
    status =
      Repo.one(
        from s in "instance_harness_status",
          where: s.instance_id == ^instance_bin,
          select: %{
            bundle_revision_id: s.bundle_revision_id,
            manifest_sha256: s.manifest_sha256,
            drift: s.drift,
            provenance: s.provenance,
            reported_at: s.reported_at
          }
      )

    if is_nil(status) do
      {:error, :harness_status_missing}
    else
      proposals =
        Repo.all(
          from p in "harness_merge_proposals",
            where: p.instance_id == ^instance_bin and p.state in @proposal_states,
            order_by: [asc: p.inserted_at, asc: p.proposal_id],
            select: %{
              proposal_id: p.proposal_id,
              artifact_id: p.artifact_id,
              target_path: p.target_path,
              state: p.state,
              preview_sha256: p.preview_sha256,
              unified_diff: p.unified_diff,
              managed_patch: p.managed_patch,
              base_content_sha256: p.base_content_sha256,
              created_at: p.inserted_at
            }
        )

      drift = status.drift || empty_drift()

      {:ok,
       %{
         "schema_version" => "symmetry.v2.harness_drift",
         "instance_id" => instance_id,
         "bundle_revision_id" => uuid_text(status.bundle_revision_id),
         "manifest_sha256" => status.manifest_sha256,
         "clean" => drift_clean?(drift),
         "drift" => normalize_drift(drift),
         "provenance" => (status.provenance || %{})["entries"] || [],
         "merge_proposals" => Enum.map(proposals, &proposal_payload/1),
         "reported_at" => iso8601(status.reported_at)
       }}
    end
  end

  # --- shared helpers ---------------------------------------------------------

  defp bundle_for_team(team_id) do
    from(r in "harness_bundle_revisions",
      where: r.team_id == ^team_id and not is_nil(r.manifest_sha256),
      order_by: [desc: r.revision],
      limit: 1,
      select: %{
        id: r.id,
        revision: r.revision,
        manifest_sha256: r.manifest_sha256,
        bundle_oid: r.bundle_oid,
        manifest: r.manifest,
        approved_by_user_id: r.approved_by_user_id,
        approved_at: r.approved_at
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      row ->
        format_bundle_row(row)
    end
  end

  defp format_bundle_row(row) do
    %{
      "revision_id" => uuid_text(row.id),
      "revision" => row.revision,
      "manifest_sha256" => row.manifest_sha256,
      "git_commit_oid" => row.bundle_oid || "",
      "approved_by_user_id" => uuid_text(row.approved_by_user_id),
      "approved_at" => iso8601(row.approved_at),
      "artifacts" => Enum.map((row.manifest || %{})["artifacts"] || [], &wire_artifact/1)
    }
  end

  defp wire_artifact(artifact) do
    Map.update(artifact, "files", [], fn files ->
      Enum.map(files, &Map.delete(&1, "content"))
    end)
  end

  defp bundle_response(team_id) do
    %{"schema_version" => "symmetry.v2.harness_bundle", "bundle" => bundle_for_team(team_id)}
  end

  defp approvals_payload(rows) do
    %{
      "schema_version" => "symmetry.v2.harness_approvals",
      "approvals" =>
        Enum.map(rows, fn row ->
          %{
            "artifact_id" => row.artifact_id,
            "content_sha256" => row.content_sha256,
            "approved_by_user_id" => uuid_text(row.approved_by_user_id),
            "approved_at" => iso8601(row.approved_at)
          }
        end)
    }
  end

  defp proposal_ack(proposal_id, artifact_id, state, preview_sha256, updated_at) do
    base = %{
      "schema_version" => "symmetry.v2.harness_merge_proposal_ack",
      "proposal_id" => proposal_id,
      "artifact_id" => artifact_id,
      "state" => state,
      "updated_at" => iso8601(updated_at)
    }

    if is_binary(preview_sha256) and preview_sha256 != "" do
      Map.put(base, "preview_sha256", preview_sha256)
    else
      base
    end
  end

  defp proposal_payload(row) do
    %{
      "proposal_id" => row.proposal_id,
      "artifact_id" => row.artifact_id,
      "target_path" => row.target_path,
      "state" => row.state,
      "preview_sha256" => row.preview_sha256,
      "unified_diff" => row.unified_diff,
      "managed_patch" => row.managed_patch,
      "base_content_sha256" => row.base_content_sha256,
      "created_at" => iso8601(row.created_at)
    }
  end

  defp lock_proposal_row(team_id, instance_bin, proposal_id) do
    Repo.one(
      from p in "harness_merge_proposals",
        where:
          p.team_id == ^team_id and p.instance_id == ^instance_bin and
            p.proposal_id == ^proposal_id,
        select: %{
          id: p.id,
          proposal_id: p.proposal_id,
          artifact_id: p.artifact_id,
          state: p.state,
          preview_sha256: p.preview_sha256,
          apply_admitted_preview_sha256: p.apply_admitted_preview_sha256,
          apply_attempt_id: p.apply_attempt_id,
          updated_at: p.updated_at
        },
        lock: "FOR UPDATE"
    )
  end

  defp normalize_attempt_id(value) when is_binary(value) do
    trimmed = String.trim(value)
    if trimmed != "" and byte_size(trimmed) <= 128, do: trimmed
  end

  defp normalize_attempt_id(_other), do: nil

  defp proposal_preview_sha256(body) do
    HarnessArtifacts.proposal_preview_sha256([
      body["artifact_id"],
      body["target_path"],
      body["content_sha256"],
      body["base_content_sha256"] || "",
      body["unified_diff"],
      body["managed_patch"] || ""
    ])
  end

  defp artifact_in_bundle?(bundle, artifact_id, content_sha256) do
    Enum.any?(bundle["artifacts"], fn artifact ->
      artifact["id"] == artifact_id and artifact["content_sha256"] == content_sha256
    end)
  end

  defp validate_artifacts(artifacts) when is_list(artifacts) do
    ids = Enum.map(artifacts, & &1["id"])

    cond do
      length(ids) != length(Enum.uniq(ids)) -> {:error, :duplicate_artifact_id}
      Enum.any?(artifacts, &unsafe_target?/1) -> {:error, :unsafe_target_path}
      true -> :ok
    end
  end

  defp validate_artifacts(_artifacts), do: {:error, :invalid_artifacts}

  defp unsafe_target?(%{"target_path" => target_path, "files" => files}) do
    path_segments = String.split(target_path, ["/", "\\"])

    Enum.any?(path_segments, &(&1 == "..")) or String.contains?(target_path, <<0>>) or
      Enum.any?(files || [], fn file ->
        segments = String.split(file["path"] || "", ["/", "\\"])
        Enum.any?(segments, &(&1 == "..")) or String.starts_with?(file["path"] || "", "/")
      end)
  end

  defp unsafe_target?(_artifact), do: true

  defp require_approval_acknowledgement(true), do: :ok
  defp require_approval_acknowledgement(_other), do: {:error, :executable_change_unacknowledged}

  defp require_executable_acknowledgement(false, _acknowledged), do: :ok
  defp require_executable_acknowledgement(true, true), do: :ok
  defp require_executable_acknowledgement(true, _other), do: {:error, :executable_change_unacknowledged}

  defp instance_context(instance_id), do: lookup_instance(instance_id, nil)
  defp team_instance_context(instance_id, team_id), do: lookup_instance(instance_id, team_id)

  defp lookup_instance(instance_id, team_id) do
    with instance_bin when not is_nil(instance_bin) <- dump_uuid(instance_id) do
      query =
        from i in "instances",
          join: u in "users",
          on: u.id == i.owner_user_id,
          where: i.id == ^instance_bin,
          select: %{id: i.id, team_id: u.team_id, owner_user_id: i.owner_user_id}

      query =
        if is_nil(team_id),
          do: query,
          else: where(query, [i, u], u.team_id == ^team_id and is_nil(i.revoked_at))

      Repo.one(query)
    end
  end

  defp approvals_for_team(team_id) do
    rows =
      Repo.all(
        from a in "harness_artifact_approvals",
          where: a.team_id == ^team_id and is_nil(a.revoked_at),
          order_by: [asc: a.artifact_id, asc: a.content_sha256],
          select: %{
            artifact_id: a.artifact_id,
            content_sha256: a.content_sha256,
            approved_by_user_id: a.approved_by_user_id,
            approved_at: a.approved_at
          }
      )

    {:ok, approvals_payload(rows)}
  end

  defp team_of_user(user_id) do
    Repo.one(from u in "users", where: u.id == ^dump_uuid(user_id), select: u.team_id)
  end

  defp team_for_user!(user_id) do
    case team_of_user(user_id) do
      nil -> Repo.rollback(:user_not_found)
      team_id -> team_id
    end
  end

  defp lock_team!(team_id) do
    Repo.one!(from t in "teams", where: t.id == ^team_id, select: t.id, lock: "FOR UPDATE")
  end

  defp drift_clean?(drift), do: Enum.all?(@drift_keys, &((drift[&1] || []) == []))
  defp normalize_drift(drift), do: Map.new(@drift_keys, &{&1, drift[&1] || []})
  defp empty_drift, do: Map.new(@drift_keys, &{&1, []})

  defp iso8601(nil), do: nil
  defp iso8601(%DateTime{} = value), do: DateTime.to_iso8601(value)
  defp iso8601(value), do: to_string(value)

  defp cast_uuid(value), do: dump_uuid(value)
  defp dump_uuid(nil), do: nil
  defp dump_uuid(<<_::128>> = value), do: value

  defp dump_uuid(value) when is_binary(value) do
    case Ecto.UUID.dump(value) do
      {:ok, binary} -> binary
      :error -> nil
    end
  end

  defp dump_uuid(_value), do: nil

  defp uuid_text(nil), do: nil
  defp uuid_text(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_text(value), do: value

  defp now, do: DateTime.utc_now()
end
