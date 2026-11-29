"""Pins the worked examples of the requirements doc (sections 3.3, 3.7, 3.9)."""

import math
import unittest

from esm_settlement import formulas as f
from esm_settlement.params import load_params


class DocWorkedExamples(unittest.TestCase):
    def setUp(self):
        self.p = load_params("v1")

    def test_expectation_bo3_blg_vs_tes(self):
        # 3.9: Δ ≈ +102 → p_game 0.643. The doc then rounds to 0.64 and gets
        # BO3 0.705 and ICF 0.833; the unrounded chain gives 0.708 and 0.826.
        pg = f.p_game(102)
        self.assertAlmostEqual(pg, 0.643, places=3)
        self.assertAlmostEqual(f.p_series(pg, f.WINS_NEEDED["BO3"]), 0.708, places=3)
        ps = f.p_series(0.64, f.WINS_NEEDED["BO3"])
        self.assertAlmostEqual(ps, 0.705, places=3)
        self.assertAlmostEqual(f.icf(ps), 0.833, places=2)
        self.assertAlmostEqual(f.surprise(True, ps), 0.295, places=3)
        self.assertAlmostEqual(f.surprise(False, ps), -0.705, places=3)

    def test_expectation_lopsided_blg_vs_loud(self):
        # 3.3: Elo 1620 vs 1380 → 0.799 per game → 0.895 per BO3 → ICF 0.376.
        pg = f.p_game(1620 - 1380)
        ps = f.p_series(pg, 2)
        self.assertAlmostEqual(pg, 0.799, places=3)
        self.assertAlmostEqual(ps, 0.895, places=3)
        self.assertAlmostEqual(f.icf(ps), 0.376, places=2)
        self.assertTrue(f.is_low_info(ps))

    def test_full_chain_win_2_1(self):
        s = self.p["scoring"]
        v = self.p["value"]
        omegas = f.game_weights(3, 2, s["game_weight"]["normal"], s["game_weight"]["decider"])
        self.assertEqual(omegas, [1.0, 1.0, 1.2])
        series = f.series_score([0.57, -0.75, 1.05], omegas)
        self.assertAlmostEqual(series, 0.3375, places=4)

        raw = f.dps_raw_series(series, 1.00, 0.833, f.opp_strength(1500, 1500, s["theta"]))
        self.assertAlmostEqual(raw, 0.281, places=3)
        dps = f.shrink(raw, sum(omegas), s["k0"])
        self.assertAlmostEqual(dps, 0.145, places=3)
        g = f.growth(dps, v["l_max"], v["kappa"])
        self.assertAlmostEqual(g, 0.051, places=3)

        b = f.next_b(100.0, g, v["eta"], v["b_ref"])
        self.assertAlmostEqual(b, 105.10, delta=0.02)
        self.assertAlmostEqual(f.reference_price(105.10, 100.0, v["rho"]), 102.52, places=2)
        self.assertAlmostEqual(f.reference_price(105.10, 108.0, v["rho"]), 106.54, places=2)

    def test_full_chain_loss_1_2(self):
        v = self.p["value"]
        g = f.growth(-0.145, v["l_max"], v["kappa"])
        self.assertAlmostEqual(g, -0.051, places=3)
        self.assertAlmostEqual(f.reference_price(94.90, 100.0, v["rho"]), 97.42, places=2)
        self.assertAlmostEqual(f.reference_price(94.90, 108.0, v["rho"]), 101.24, delta=0.011)

    def test_surprise_has_zero_expectation(self):
        for p in (0.1, 0.5, 0.9):
            self.assertAlmostEqual(p * f.surprise(True, p) + (1 - p) * f.surprise(False, p), 0.0)

    def test_mean_reversion_soft_ceiling(self):
        # 3.7: at B = 300 the pull is about −0.55% per day; at B = 100 it is zero.
        v = self.p["value"]
        self.assertAlmostEqual(f.mean_reversion(300.0, v["eta"], v["b_ref"]), -0.0055, places=4)
        self.assertEqual(f.mean_reversion(100.0, v["eta"], v["b_ref"]), 0.0)

    def test_growth_is_capped(self):
        v = self.p["value"]
        self.assertLess(f.growth(1.0, v["l_max"], v["kappa"]), v["l_max"])
        self.assertAlmostEqual(f.growth(1.0, v["l_max"], v["kappa"]), 0.19, places=2)

    def test_series_helpers(self):
        self.assertEqual(f.game_weights(2, 2), [1.0, 1.0])  # 2:0 has no decider
        self.assertEqual(f.game_weights(5, 3), [1.0, 1.0, 1.0, 1.0, 1.2])
        self.assertEqual(f.game_weights(1, 1), [1.0])
        self.assertAlmostEqual(f.p_series(0.5, 3), 0.5)
        self.assertAlmostEqual(f.dps_raw_day([0.2, 0.4], [3.2, 3.2]), 0.3)

    def test_tech_score_weights_and_missing(self):
        w = self.p["scoring"]["tech_weights"]
        self.assertAlmostEqual(sum(w.values()), 1.0)
        z = {"kda": 1.0, "kp": 1.0, "dpm": 1.0, "gpm": 1.0, "vspm": None}
        t, missing = f.tech_score(z, w)
        self.assertAlmostEqual(t, 1.0)
        self.assertEqual(missing, ["vspm"])
        self.assertEqual(f.zscore(100.0, 0.0, 1.0), 3.0)
        self.assertEqual(f.kda(4, 0, 6), 10.0)

    def test_elo_update_is_zero_sum(self):
        a, b = f.elo_update(1600, 1500, True, 24)
        self.assertAlmostEqual(a + b, 3100)
        self.assertAlmostEqual(a - 1600, 24 * (1 - f.p_game(100)))
        self.assertTrue(math.isclose(f.p_game(100), 0.64, abs_tol=0.001))


if __name__ == "__main__":
    unittest.main()
