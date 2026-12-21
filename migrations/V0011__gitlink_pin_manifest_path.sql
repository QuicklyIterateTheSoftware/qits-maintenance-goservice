-- qits-4340: the scan recorded every gitlink pin at manifest_path
-- '.gitmodules', but qits-release requires a gitlink change's manifest path to
-- be the submodule's path .gitmodules declares (it refused qits-idp-goservice's
-- bump of qits-idp-frontend at 'webui'). The scan now writes the submodule path,
-- which the pin's location already carries as 'submodule:<path>'; rewrite the
-- rows written before. mt_main_pin never holds gitlink pins and mt_gitlink_pin
-- holds paths inside the submodule, so neither needs it.
update mt_pin
   set manifest_path = substr(location, length('submodule:') + 1)
 where ecosystem = 'gitlink'
   and manifest_path = '.gitmodules'
   and location like 'submodule:%';
