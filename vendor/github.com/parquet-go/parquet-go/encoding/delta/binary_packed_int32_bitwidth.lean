/-
Lean 4.36.0, using only Std. Check from the repository root:
  lean -R encoding/delta -o encoding/delta/binary_packed_int32_bitwidth.olean encoding/delta/binary_packed_int32_bitwidth.lean
  LEAN_PATH=encoding/delta leanchecker binary_packed_int32_bitwidth
The #print axioms commands below audit every theorem.
-/
import Std

-- A word fits in k bits exactly when it is below 2^k, including k=0.
-- Instruction semantics, memory layout and the Go ABI are unmodeled premises.
namespace Width

theorem or_fits (x y k : Nat) :
    x ||| y < 2^k ↔ x < 2^k ∧ y < 2^k := by
  constructor
  · intro h
    exact ⟨Nat.lt_of_le_of_lt Nat.left_le_or h, Nat.lt_of_le_of_lt Nat.right_le_or h⟩
  · rintro ⟨hx, hy⟩
    exact Nat.or_lt_two_pow hx hy

theorem fold_fits (xs : List Nat) (k : Nat) :
    xs.foldr (· ||| ·) 0 < 2^k ↔ ∀ x ∈ xs, x < 2^k := by
  induction xs with
  | nil => simp [Nat.two_pow_pos]
  | cons x xs ih => simp [or_fits, ih]

theorem max_fits (xs : List Nat) (k : Nat) :
    xs.foldr max 0 < 2^k ↔ ∀ x ∈ xs, x < 2^k := by
  induction xs with
  | nil => simp [Nat.two_pow_pos]
  | cons x xs ih => simp [Nat.max_lt, ih]

theorem same_width (xs : List Nat) (k : Nat) :
    xs.foldr (· ||| ·) 0 < 2^k ↔ xs.foldr max 0 < 2^k := by
  rw [fold_fits, max_fits]

-- Each lane after the two 256-bit memory folds and the register OR.
def lane (b : Nat → Nat) (i : Nat) : Nat :=
  (b i ||| b (i + 16)) ||| (b (i + 8) ||| b (i + 24))

-- Extract the high 128 bits, OR into the low half, shift 8 bytes,
-- OR the two 64-bit halves, then scalar OR of the remaining two words.
def tree (b : Nat → Nat) : Nat :=
  ((lane b 0 ||| lane b 4) ||| (lane b 2 ||| lane b 6)) |||
  ((lane b 1 ||| lane b 5) ||| (lane b 3 ||| lane b 7))

def words (b : Nat → Nat) : List Nat :=
  [b 0, b 1, b 2, b 3, b 4, b 5, b 6, b 7, b 8, b 9, b 10, b 11, b 12, b 13, b 14, b 15, b 16, b 17, b 18, b 19, b 20, b 21, b 22, b 23, b 24, b 25, b 26, b 27, b 28, b 29, b 30, b 31]

theorem tree_is_fold (b : Nat → Nat) :
    tree b = (words b).foldr (· ||| ·) 0 := by
  simp only [tree, lane, words, List.foldr_cons, List.foldr_nil,
    Nat.reduceAdd, Nat.or_zero]
  ac_rfl

theorem tree_width (b : Nat → Nat) (k : Nat) :
    tree b < 2^k ↔ (words b).foldr max 0 < 2^k := by
  rw [tree_is_fold, same_width]

-- VEXTRACTI128 $0 instead of $1 drops the high 128-bit half.
-- b[4]=1 is a concrete counterexample to that wrong reduction.
def witness (i : Nat) : Nat := if i = 4 then 1 else 0

def brokenTree (b : Nat → Nat) : Nat :=
  (lane b 0 ||| lane b 2) ||| (lane b 1 ||| lane b 3)

theorem broken_extract :
    ¬ (brokenTree witness < 2^0 ↔ (words witness).foldr max 0 < 2^0) := by decide

end Width
#print axioms Width.or_fits
#print axioms Width.fold_fits
#print axioms Width.max_fits
#print axioms Width.same_width
#print axioms Width.tree_is_fold
#print axioms Width.tree_width
#print axioms Width.broken_extract
