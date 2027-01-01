defmodule SymmetryControl.DbGuardTest do
  # async: false because the Repo config is application env.
  use SymmetryControl.DataCase, async: false

  test "the wipe refuses a database that is not named like a test database" do
    for name <- ["symmetry_dev", "symmetry_control_dev", "symmetry_test_backup"] do
      put_env(Repo, Keyword.put(Repo.config(), :database, name))

      assert_raise RuntimeError, ~r/refusing to wipe "#{name}"/, fn -> SymmetryControl.Db.reset!() end
    end
  end
end
