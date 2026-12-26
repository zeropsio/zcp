# Lines of a recipe's YAML, as the authoring gates read them

- YL-COMMENT — A gate reads the value a line of a recipe's import or zerops.yaml gives without the comment after it. Breaks: a commented service, setup, type or priority is judged as another, so a recipe is refused for what it does not say, or a gap passes.
