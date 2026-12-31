defmodule SymmetryControl.Accounts.EnrollmentConcurrencyTest do
  @moduledoc "Needs two real connections: the proof deadline is re-read after waiting on the instance row lock."
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Settings

  test "a proof that expires while blocked on the instance lock rolls back entirely" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    receipts = count("enrollment_receipts")

    holder =
      hold!(fn ->
        Repo.one!(from i in Accounts.Instance, where: i.id == ^instance.id, lock: "FOR UPDATE")
      end)

    # The deadline (`exp + skew`, whole seconds) is real wall-clock time, 0.5 to 1.5 s away.
    deadline = div(System.system_time(:millisecond) + 1_500, 1_000)

    proof =
      EntraStub.enrollment_token(%{
        "tid" => user.entra_tid,
        "oid" => user.entra_oid,
        "exp" => deadline - Settings.clock_skew_seconds()
      })

    attrs = Fixtures.instance_attrs(machine_fingerprint: instance.record.machine_fingerprint)
    enroller = Task.async(fn -> Accounts.enroll_instance(proof, attrs) end)
    wait_blocked_on!(holder)

    Process.send_after(self(), :deadline_passed, max(deadline * 1_000 - System.system_time(:millisecond), 0))
    assert_receive :deadline_passed, 3_000
    release!(holder)

    assert {:error, {:entra, :token_expired}} = Task.await(enroller)
    assert {:ok, _} = Accounts.authenticate_instance(instance.token)
    assert count("enrollment_receipts") == receipts
  end
end
