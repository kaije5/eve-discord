-- L03 (build planner, design G1): the build tree reads the SDE recipes that make a product. The
-- table is keyed by blueprint, so without this index each lookup by product would scan every
-- recipe. Industry owns versions 0040 to 0049. 0046 is numbered below the 0050 that databases
-- already hold; the runner applies any unapplied version in any order.
CREATE INDEX industry_sde_recipes_product
    ON industry_sde_recipes (product_type_id, blueprint_type_id);
