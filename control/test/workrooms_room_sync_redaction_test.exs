defmodule SymmetryControl.Workrooms.RoomSyncRedactionTest do
  @moduledoc """
  Goal 0034c: contiguous room sync with Sequence Tombstones and redaction non-leakage.

  Every case reads the production `Workrooms.Query`, `Workrooms.Redaction`,
  `Workrooms.EventLog`, `Workrooms.Command`, and `Workrooms.Admission` seams from a real
  PostgreSQL snapshot. Reader replay applies those responses with the documented
  watermark rules; assertions name response fields, sequences, and readback rows only.
  """

  use SymmetryControl.DataCase, async: false
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Worktrees.WriterLock

  @secret "SECRET-redaction-payload"
  @local_worktree_id String.duplicate("a", 64)

  setup do
    user = user()
    project = project()
    {instance, _token} = instance(user)

    %{
      user: user,
      project: project,
      instance: instance,
      credential: user_credential(user)
    }
  end

  test "lost, duplicated, reordered, and stale responses keep a contiguous reader prefix", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 0})
    publish_events(room, ctx.credential, 4)

    # Duplicated delivery: the same authoritative snapshot applied twice keeps one copy.
    snapshot = join!(room, ctx.credential, 0, 0)
    reader = apply_response(new_reader(), snapshot)
    assert reader.room_seq == 4
    assert event_seqs(reader) == [1, 2, 3, 4]

    duplicated = apply_response(reader, snapshot)
    assert duplicated == reader

    # Reordered delivery: a tail delta arrives before the covering delta. The reader
    # buffers the tail (gap) and applies both once the covering range lands.
    tail = join!(room, ctx.credential, 3, 0)
    covering = join!(room, ctx.credential, 1, 0)
    assert tail["mode"] == "delta"
    assert covering["mode"] == "delta"
    assert Enum.map(tail["events"], & &1["seq"]) == [4]
    assert Enum.map(covering["events"], & &1["seq"]) == [2, 3, 4]

    reader = new_reader() |> Map.put(:room_seq, 1) |> Map.put(:events, %{1 => :applied})
    buffered = apply_response(reader, tail)
    assert buffered.room_seq == 1
    assert event_seqs(buffered) == [1]

    recovered = apply_response(buffered, covering)
    assert recovered.room_seq == 4
    assert event_seqs(recovered) == [1, 2, 3, 4]

    # Lost delivery: the notification is dropped, then the reader re-pulls from its own
    # watermark and receives the missing committed range from the authoritative read.
    lost_reader = new_reader() |> apply_response(join!(room, ctx.credential, 0, 0)) |> Map.put(:room_seq, 2)
    lost_reader = %{lost_reader | events: Map.take(lost_reader.events, [1, 2])}

    repull = join!(room, ctx.credential, lost_reader.room_seq, lost_reader.redaction_version)
    assert Enum.map(repull["events"], & &1["seq"]) == [3, 4]
    recovered = apply_response(lost_reader, repull)
    assert recovered.room_seq == 4
    assert event_seqs(recovered) == [1, 2, 3, 4]

    # A cursor beyond the committed cut (a reset client) recovers through one snapshot.
    reset = join!(room, ctx.credential, 99, 0)
    assert reset["mode"] == "snapshot"
    assert reset["room_seq"] == room_row(room).room_seq

    # A gap the reader cannot close through buffering recovers through the authoritative
    # event page, which is contiguous from the requested cursor to the committed cut.
    page = events!(room, ctx.credential, after_seq: 2)
    assert Enum.map(page["events"], & &1["seq"]) == [3, 4]
    assert page["cut_seq"] == 4

    # No committed response may regress the reader watermark: a real earlier read replayed
    # after a newer one is ignored, while the newer response keeps the full prefix.
    publish_events(room, ctx.credential, 1, "after-stale")
    later = apply_response(recovered, join!(room, ctx.credential, 0, 0))
    assert later.room_seq == 5
    assert apply_response(later, snapshot) == later
    assert event_seqs(later) == [1, 2, 3, 4, 5]
  end

  test "joins and deltas keep every sequence including redaction tombstones", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 0})
    publish_events(room, ctx.credential, 2)
    secret_seq = post_secret(room, ctx.credential, "sync-secret")
    assert secret_seq == 3

    assert {:ok, redacted} = Redaction.redact(room, ctx.credential, secret_seq, "operator request", "redact-1")
    assert redacted.redaction_version == 1
    assert redacted.event["payload"]["target_seq"] == secret_seq
    assert redacted.event["seq"] == 4

    snapshot = join!(room, ctx.credential, 0, 1)
    assert snapshot["mode"] == "snapshot"
    assert snapshot["redaction_version"] == 1
    assert Enum.map(snapshot["snapshot"]["recent_events"], & &1["seq"]) == [1, 2, 3, 4]
    assert tombstone?(snapshot["snapshot"]["recent_events"], secret_seq)
    refute encoded(snapshot) =~ @secret

    delta = join!(room, ctx.credential, 1, 1)
    assert delta["mode"] == "delta"
    assert Enum.map(delta["events"], & &1["seq"]) == [2, 3, 4]
    assert tombstone?(delta["events"], secret_seq)
    refute encoded(delta) =~ @secret

    page = events!(room, ctx.credential, after_seq: 0)
    assert Enum.map(page["events"], & &1["seq"]) == [1, 2, 3, 4]
    assert page["redaction_version"] == 1
    assert tombstone?(page["events"], secret_seq)
    refute encoded(page) =~ @secret

    assert {:ok, projection} = Query.room_state_projection(room)
    assert projection["room_seq"] == 4
    assert projection["redaction_version"] == 1
    assert is_integer(projection["state_version"])
    refute encoded(projection) =~ @secret

    # The tombstone is content-free at rest as well as on every response.
    assert Repo.one!(
             from(e in "room_events",
               where: e.workroom_id == type(^room, :binary_id) and e.seq == ^secret_seq,
               select: %{payload: e.payload, is_quarantined: e.is_quarantined}
             )
           ) == %{payload: %{}, is_quarantined: true}
  end

  test "a redacted steer payload is withheld from the pending command surface", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 1})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(run)

    assert {:ok, message} =
             Messages.post_message(room, ctx.credential, %{
               body: "@codex #{@secret}",
               client_msg_id: "secret-steer"
             })

    [command] = Command.pending(room, run_credential(run))
    assert command.covered_room_seq == message.seq
    assert command.payload["body"] =~ @secret

    assert {:ok, _redacted} = Redaction.redact(room, ctx.credential, message.seq, "leak", "redact-steer")

    # The command is no longer deliverable, and its durable payload no longer carries the body.
    assert Command.pending(room, run_credential(run)) == []

    assert Repo.one!(
             from(c in "run_commands",
               where: c.run_id == type(^run.run_id, :binary_id),
               select: %{state: c.state, payload: c.payload}
             )
           ) == %{state: "rejected", payload: %{"redacted" => true, "target_seq" => message.seq}}
  end

  test "turn seeds build tombstones instead of redacted content", ctx do
    worktree_id = worktree(ctx.instance, %{local_worktree_id: @local_worktree_id})
    task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: worktree_id})
    room = workroom(ctx.project, %{task_id: task_id, max_agent_hops: 1})

    assert {:ok, message} =
             Messages.post_message(room, ctx.credential, %{
               body: "@codex @claude_code #{@secret}",
               client_msg_id: "secret-seed"
             })

    # A run admitted before the redaction cannot start against the superseded epoch.
    requests = requests_for(room, message.seq)
    assert requests |> Enum.map(& &1.target) |> Enum.sort() == ["claude_code", "codex"]
    [before_request] = Enum.filter(requests, &(&1.target == "codex"))
    [after_request] = Enum.filter(requests, &(&1.target == "claude_code"))

    admitted_before = admit!(room, ctx.instance, before_request.id, @local_worktree_id)
    credential_before = admitted_credential(admitted_before, ctx.instance, ctx.user)
    assert admitted_before["seed_room_seq"] == message.seq

    assert {:ok, _redacted} = Redaction.redact(room, ctx.credential, message.seq, "leak", "redact-seed")
    cut_after = room_seq(room)

    assert {:error, :stale_redaction_version} =
             Steering.start_turn(admitted_before["run_id"], credential_before, %{
               turn_id: "seed-before",
               steer_mode: "unsupported",
               seed_room_seq: admitted_before["seed_room_seq"],
               redaction_version: admitted_before["redaction_version"],
               claim_id: admitted_before["claim_id"]
             })

    stop_unstarted_writer!(admitted_before, ctx.instance)

    # A request still pending across the redaction receives a tombstone, never the payload.
    admitted_after = admit!(room, ctx.instance, after_request.id, @local_worktree_id)
    seed = admitted_after["seed_payload"]

    assert admitted_after["seed_room_seq"] == cut_after
    assert admitted_after["redaction_version"] == 1
    refute admitted_after["canonical_seed_json"] =~ @secret
    refute encoded(seed) =~ @secret
    assert Enum.map(seed["seed_events"], & &1["seq"]) == Enum.to_list(1..cut_after)
    assert tombstone?(seed["seed_events"], message.seq)
    stop_unstarted_writer!(admitted_after, ctx.instance)

    assert {:ok, second} =
             Messages.post_message(room, ctx.credential, %{
               body: "@claude_code after redaction",
               client_msg_id: "after-redaction"
             })

    [second_request] = requests_for(room, second.seq)
    admitted_later = admit!(room, ctx.instance, second_request.id, @local_worktree_id)
    later_seed = admitted_later["seed_payload"]

    assert admitted_later["seed_room_seq"] == second.seq
    assert admitted_later["redaction_version"] == 1
    assert Enum.map(later_seed["seed_events"], & &1["seq"]) == [second.seq]
    refute admitted_later["canonical_seed_json"] =~ @secret
    refute Enum.any?(later_seed["seed_events"], &(&1["seq"] == message.seq))
  end

  test "held-draft reconciliation inputs carry tombstones rather than redacted content", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 1})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(room, ctx.credential, %{
               body: "missed #{@secret}",
               client_msg_id: "secret-held"
             })

    assert {:ok, held} =
             Messages.hold_stale_reply(room, run.run_id, run_credential(run), %{
               claim_id: run.claim_id,
               turn_id: turn.turn_id,
               body: "stale draft"
             })

    assert held.state == "reconciling"
    reconcile = held.reconcile_request_id
    assert is_binary(reconcile)

    assert {:ok, _redacted} = Redaction.redact(room, ctx.credential, message.seq, "leak", "redact-held")

    admitted = admit!(room, ctx.instance, reconcile)
    seed = admitted["seed_payload"]

    assert admitted["access_mode"] == "readonly"
    assert seed["held_event_seq"] == held.seq
    assert seed["redacted"] == true
    assert seed["redacted_seqs"] == [message.seq]
    refute admitted["canonical_seed_json"] =~ @secret

    assert Enum.map(seed["missed_events"], & &1["seq"]) == Enum.to_list(1..seed["to_seq"])
    assert tombstone?(seed["missed_events"], message.seq)
    assert seed["held_event"]["seq"] == held.seq
    assert seed["held_event"]["kind"] == "held_draft"
  end

  test "must-fail: redaction between the initial read and a later catch-up cannot restore the payload", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 0})

    assert {:ok, message} =
             Messages.post_message(room, ctx.credential, %{
               body: "initial #{@secret}",
               client_msg_id: "secret-catchup"
             })

    target_seq = message.seq
    assert target_seq == 1

    initial = join!(room, ctx.credential, 0, 0)
    assert initial["redaction_version"] == 0
    assert encoded(initial["snapshot"]["recent_events"]) =~ @secret

    assert {:ok, _redacted} = Redaction.redact(room, ctx.credential, target_seq, "leak", "redact-catchup")

    # The delayed catch-up still presents the pre-redaction epoch: a snapshot is mandatory.
    catch_up = join!(room, ctx.credential, target_seq, 0)
    assert catch_up["mode"] == "snapshot"
    assert catch_up["redaction_version"] == 1
    refute encoded(catch_up) =~ @secret
    assert tombstone?(catch_up["snapshot"]["recent_events"], target_seq)

    # The current-epoch catch-up is a contiguous delta that carries the redaction record
    # naming the tombstoned sequence; the tombstone itself stays in the snapshot window.
    current = join!(room, ctx.credential, target_seq, 1)
    assert current["mode"] == "delta"
    assert Enum.map(current["events"], & &1["seq"]) == [2]
    assert hd(current["events"])["kind"] == "redaction_applied"
    assert hd(current["events"])["payload"]["target_seq"] == target_seq
    refute encoded(current) =~ @secret
    assert current["redaction_version"] == 1

    # Applying the delayed initial response after the newer authoritative read never
    # restores the cached payload or regresses the watermark.
    reader =
      new_reader()
      |> apply_response(catch_up)
      |> apply_response(current)
      |> apply_response(initial)

    assert reader.redaction_version == 1
    assert reader.room_seq == room_row(room).room_seq
    assert event_seqs(reader) == [1, 2]
    refute encoded(Map.values(reader.events)) =~ @secret
  end

  test "must-fail: a stale or delayed response cannot overwrite a newer reader state", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 0})
    secret_seq = post_secret(room, ctx.credential, "stale-secret")
    publish_events(room, ctx.credential, 1)

    older = join!(room, ctx.credential, 0, 0)
    assert older["mode"] == "snapshot"
    assert older["room_seq"] == 2
    assert encoded(older["snapshot"]["recent_events"]) =~ @secret

    publish_events(room, ctx.credential, 2, "later")

    assert {:ok, _redacted} = Redaction.redact(room, ctx.credential, secret_seq, "leak", "redact-stale")
    newer = join!(room, ctx.credential, 0, 1)

    assert newer["room_seq"] > older["room_seq"]
    assert newer["redaction_version"] > older["redaction_version"]
    assert is_integer(newer["state_version"]) and is_integer(older["state_version"])
    assert tombstone?(newer["snapshot"]["recent_events"], secret_seq)

    reader = apply_response(new_reader(), newer)
    assert reader.room_seq == newer["room_seq"]

    stale_applied = apply_response(reader, older)
    assert stale_applied == reader
    assert stale_applied.room_seq == newer["room_seq"]
    assert stale_applied.redaction_version == newer["redaction_version"]
    assert event_seqs(stale_applied) == Enum.to_list(1..newer["room_seq"])
    refute encoded(Map.values(stale_applied.events)) =~ @secret
  end

  @tag timeout: 180_000
  test "generated delivery orders retain a contiguous committed prefix", ctx do
    check all(
            first_count <- integer(1..3),
            extra_count <- integer(0..2),
            cursor <- integer(0..7),
            duplicate? <- boolean(),
            max_runs: 30
          ) do
      room = workroom(ctx.project, %{max_agent_hops: 0})
      publish_events(room, ctx.credential, first_count)
      cut = first_count
      assert room_seq(room) == cut

      snapshot = join!(room, ctx.credential, 0, 0)
      reader = apply_response(new_reader(), snapshot)
      assert reader.room_seq == cut
      assert event_seqs(reader) == Enum.to_list(1..cut)

      # Commit more events after the reader's cut, so deltas must actually advance it.
      publish_events(room, ctx.credential, extra_count, "extra")
      cut_after = room_seq(room)
      assert cut_after == cut + extra_count

      # Deliver a generated cursor, which may or may not cover the reader's range, and may be
      # duplicated. Every intermediate state must stay a contiguous committed prefix.
      distractor = cursor |> min(cut_after) |> max(0)
      distractor_response = join!(room, ctx.credential, distractor, 0)
      assert contiguous_from?(response_events(distractor_response), distractor)

      reader = apply_response(reader, distractor_response)
      assert reader.room_seq >= cut and reader.room_seq <= cut_after
      assert event_seqs(reader) == Enum.to_list(1..reader.room_seq)

      reader =
        if duplicate?,
          do: apply_response(reader, distractor_response),
          else: reader

      assert event_seqs(reader) == Enum.to_list(1..reader.room_seq)

      # The covering delta from the reader's own cut always closes the range.
      covering = join!(room, ctx.credential, reader.room_seq, 0)
      recovered = apply_response(reader, covering)
      assert recovered.room_seq == cut_after
      assert event_seqs(recovered) == Enum.to_list(1..cut_after)

      # A real earlier response replayed after a strictly newer state must be ignored.
      if extra_count > 0 do
        assert recovered.room_seq > snapshot["room_seq"]
        assert apply_response(recovered, snapshot) == recovered
      end
    end
  end

  # ---------------------------------------------------------------------------
  # Reader replay model
  # ---------------------------------------------------------------------------

  defp new_reader, do: %{room_seq: 0, redaction_version: 0, state_version: 0, events: %{}, buffer: %{}}

  defp apply_response(reader, %{"room_seq" => cut} = response) do
    cond do
      not is_integer(cut) ->
        reader

      cut < reader.room_seq ->
        reader

      response["redaction_version"] < reader.redaction_version ->
        reader

      response["mode"] == "snapshot" ->
        events = Map.new(response["snapshot"]["recent_events"], &{&1["seq"], &1})

        %{
          reader
          | room_seq: cut,
            redaction_version: response["redaction_version"],
            state_version: response["state_version"],
            events: events,
            buffer: %{}
        }

      true ->
        buffered =
          response["events"]
          |> Enum.filter(&(&1["seq"] > reader.room_seq))
          |> Enum.reduce(reader.buffer, fn event, acc -> Map.put(acc, event["seq"], event) end)

        settle(%{
          reader
          | redaction_version: response["redaction_version"],
            state_version: Map.get(response, "state_version", reader.state_version),
            buffer: buffered
        })
    end
  end

  defp apply_response(reader, _response), do: reader

  defp settle(reader) do
    case Map.pop(reader.buffer, reader.room_seq + 1) do
      {nil, _remaining} ->
        reader

      {event, remaining} ->
        settle(%{
          reader
          | room_seq: reader.room_seq + 1,
            buffer: remaining,
            events: Map.put(reader.events, event["seq"], event)
        })
    end
  end

  defp response_events(%{"mode" => "snapshot"} = response), do: response["snapshot"]["recent_events"]
  defp response_events(%{"mode" => "delta"} = response), do: response["events"]

  defp contiguous_from?([], _after_seq), do: true

  defp contiguous_from?(events, after_seq) do
    Enum.map(events, & &1["seq"]) == Enum.to_list((after_seq + 1)..(after_seq + length(events)))
  end

  defp event_seqs(reader), do: reader.events |> Map.keys() |> Enum.sort()

  # ---------------------------------------------------------------------------
  # Production calls
  # ---------------------------------------------------------------------------

  defp publish_events(room, credential, count, prefix \\ "sync")

  defp publish_events(_room, _credential, 0, _prefix), do: []

  defp publish_events(room, credential, count, prefix) do
    for index <- 1..count do
      assert {:ok, receipt} =
               Messages.post_message(room, credential, %{
                 body: "#{prefix} message #{index}",
                 client_msg_id: "#{prefix}-#{index}"
               })

      receipt
    end
  end

  defp post_secret(room, credential, client_msg_id) do
    assert {:ok, receipt} =
             Messages.post_message(room, credential, %{
               body: "@codex #{@secret}",
               client_msg_id: client_msg_id
             })

    receipt.seq
  end

  defp join!(room, credential, after_seq, redaction_version) do
    assert {:ok, response} = Query.join(room, credential, after_seq, redaction_version)
    response
  end

  defp events!(room, credential, opts) do
    assert {:ok, page} = Query.events(room, credential, opts)
    page
  end

  defp admit!(room, instance, request_id, local_worktree_id \\ nil) do
    attrs = %{claim_id: Ecto.UUID.generate(), request_id: request_id}
    attrs = if local_worktree_id, do: Map.put(attrs, :local_worktree_id, local_worktree_id), else: attrs

    assert {:ok, admitted} = Admission.admit_next(room, instance_credential(instance), attrs)
    admitted
  end

  defp stop_unstarted_writer!(admitted, instance) do
    transition_id =
      "prelaunch-" <>
        (:sha256 |> :crypto.hash(admitted["run_id"]) |> Base.encode16(case: :lower) |> binary_part(0, 32))

    attrs = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => admitted["claim_id"],
      "transition_id" => transition_id,
      "state" => "failed"
    }

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(admitted["run_id"], transition_id, attrs, instance_credential(instance))

    assert {:ok, %{released: true}} =
             WriterLock.no_launch_stop!(admitted["worktree_id"], instance_credential(instance), %{
               "schema_version" => "symmetry.v2.no_launch_stop",
               "run_id" => admitted["run_id"],
               "claim_id" => admitted["claim_id"],
               "local_worktree_id" => admitted["local_worktree_id"]
             })
  end

  defp admitted_credential(admitted, instance, user) do
    %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: instance.id,
      user_id: user.id,
      raw_token: admitted["run_token"]
    }
  end

  # ---------------------------------------------------------------------------
  # Durable reads
  # ---------------------------------------------------------------------------

  defp room_row(room_id) do
    Repo.one!(
      from(w in "workrooms",
        where: w.id == type(^room_id, :binary_id),
        select: %{room_seq: w.room_seq}
      )
    )
  end

  defp room_seq(room_id), do: room_row(room_id).room_seq

  defp requests_for(room_id, cause_seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^cause_seq,
      order_by: [asc: e.inserted_at],
      select: %{id: e.id, target: e.target_agent_profile, disposition: e.disposition}
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | id: Ecto.UUID.load!(&1.id)})
  end

  defp tombstone?(events, seq) do
    case Enum.find(events, &(&1["seq"] == seq)) do
      %{"kind" => "quarantined_tombstone"} = event -> Map.get(event, "payload", %{}) in [nil, %{}]
      _other -> false
    end
  end

  defp encoded(value), do: Jason.encode!(value)
end
