# Recipe categories a sync leaves out (`.sync.yaml` exclude_categories)

- SYNC-EXCLUDE — Every recipe list the sync asks Strapi for (a recipe pull, cache clear's slug list) leaves out exactly the categories `.sync.yaml`'s exclude_categories names (service-utility by default), and none when it names none. Breaks: a configured category is parsed and ignored, the URL hardcoding service-utility.
