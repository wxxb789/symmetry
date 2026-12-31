defmodule SymmetryControl.Worktrees.StopProofTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts
  alias SymmetryControl.Worktrees.StopProof

  @run_id Ecto.UUID.generate()
  @claim_id Ecto.UUID.generate()
  @proof %{"run_id" => @run_id, "claim_id" => @claim_id, "os_mechanism" => "systemd_scope", "wait_stopped" => true}

  test "every known OS mechanism yields a proof the schema and the normalizer both accept" do
    for mechanism <- ~w(windows_job_object linux_process_group systemd_scope) do
      proof = %{@proof | "os_mechanism" => mechanism}

      assert StopProof.normalize(proof) == {:ok, proof}
      assert Contracts.validate("stop-proof", proof) == :ok
    end
  end

  test "atom keys normalize to the string-keyed wire shape" do
    atoms = Map.new(@proof, fn {key, value} -> {String.to_atom(key), value} end)

    assert StopProof.normalize(atoms) == {:ok, @proof}
  end

  test "any other shape is refused by both the schema and the normalizer" do
    refused =
      [
        extra_key: Map.put(@proof, "launch_id", @run_id),
        wait_not_stopped: %{@proof | "wait_stopped" => false},
        wait_stopped_as_string: %{@proof | "wait_stopped" => "true"},
        unknown_mechanism: %{@proof | "os_mechanism" => "kill_9"},
        malformed_run_id: %{@proof | "run_id" => "run-1"},
        malformed_claim_id: %{@proof | "claim_id" => "claim-1"}
      ] ++
        for key <- Map.keys(@proof), defect <- [:missing, nil] do
          proof = if defect, do: Map.delete(@proof, key), else: Map.put(@proof, key, nil)
          {"#{defect || "nil"} #{key}", proof}
        end

    for {label, proof} <- refused do
      assert StopProof.normalize(proof) == :error, "normalizer accepted #{label}"
      assert {:error, :schema_invalid, _} = Contracts.validate("stop-proof", proof), "schema accepted #{label}"
    end
  end

  test "a key given both as atom and string is ambiguous, and a non-map is no proof" do
    ambiguous = @proof |> Map.delete("claim_id") |> Map.put(:run_id, @run_id)

    assert StopProof.normalize(ambiguous) == :error
    assert StopProof.normalize([@proof]) == :error
  end

  test "matches?/3 requires a valid proof naming exactly this Run and claim" do
    assert StopProof.matches?(@proof, @run_id, @claim_id)
    refute StopProof.matches?(@proof, @claim_id, @claim_id)
    refute StopProof.matches?(@proof, @run_id, @run_id)
    refute StopProof.matches?(%{@proof | "wait_stopped" => false}, @run_id, @claim_id)
  end
end
